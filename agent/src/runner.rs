//! runner：真正执行的那个进程。
//!
//! 与 agent 的分工是安全边界，不是代码整洁：
//!   agent  有网、只读   → 被攻破最多是「上报假数据」
//!   runner 无网、可写   → 被攻破也传不出去、拉不到二阶段 payload
//!
//! 两者之间只有一条本地 unix socket，消息是**结构化的执行器调用**，
//! 不是 shell 字符串。所以即使 agent 被完全控制，能下发的也只是
//! `modules.rs` 里编译进去的那几个动作。

use std::collections::BTreeMap;
use std::fs;
use std::io::{BufRead, BufReader, Write};
use std::os::unix::fs::PermissionsExt;
use std::os::unix::io::AsRawFd;
use std::os::unix::net::{UnixListener, UnixStream};
use std::sync::mpsc;
use std::thread;
use std::time::{Duration, Instant};

use serde::Deserialize;
use serde_json::json;

use crate::config::Config;
use crate::modules;

extern "C" {
    fn flock(fd: i32, operation: i32) -> i32;
}
const LOCK_EX: i32 = 2;
const LOCK_NB: i32 = 4;

#[derive(Deserialize)]
struct ExecRequest {
    task_id: String,
    /// 服务端下发的执行器描述：{"module":"echo"} 或 {"script":"df -h"}，含 dry_run。
    spec: serde_json::Value,
    #[serde(default)]
    params: BTreeMap<String, String>,
    #[serde(default = "default_timeout")]
    timeout_sec: u64,
}

fn default_timeout() -> u64 {
    300
}

pub fn run(cfg: Config) -> ! {
    if let Err(e) = serve(&cfg) {
        eprintln!("runner 启动失败: {e}");
        std::process::exit(2);
    }
    loop {
        thread::sleep(Duration::from_secs(3600));
    }
}

fn serve(cfg: &Config) -> Result<(), String> {
    if let Some(parent) = cfg.sock.parent() {
        fs::create_dir_all(parent).map_err(|e| format!("创建 {} 失败: {e}", parent.display()))?;
    }

    // 上次崩溃留下的 socket 文件：能连上说明有另一个 runner 在跑，不能抢；
    // 连不上就是残留，删掉重建。
    if cfg.sock.exists() {
        match UnixStream::connect(&cfg.sock) {
            Ok(_) => return Err(format!("{} 已被占用，可能已有 runner 在运行", cfg.sock.display())),
            Err(_) => {
                let _ = fs::remove_file(&cfg.sock);
            }
        }
    }

    let listener =
        UnixListener::bind(&cfg.sock).map_err(|e| format!("绑定 {} 失败: {e}", cfg.sock.display()))?;
    // root:root 0660 —— 只有 agent 进程（同属 root）能连
    let _ = fs::set_permissions(&cfg.sock, fs::Permissions::from_mode(0o660));

    eprintln!("ops-hub-runner 就绪，监听 {}", cfg.sock.display());

    for conn in listener.incoming() {
        match conn {
            Ok(stream) => {
                let dir = cfg.state_dir.clone();
                thread::spawn(move || {
                    if let Err(e) = handle(stream, &dir) {
                        eprintln!("处理连接失败: {e}");
                    }
                });
            }
            Err(e) => eprintln!("接受连接失败: {e}"),
        }
    }
    Ok(())
}

fn handle(stream: UnixStream, state_dir: &std::path::Path) -> Result<(), String> {
    let mut writer = stream.try_clone().map_err(|e| e.to_string())?;
    let mut reader = BufReader::new(stream);

    let mut line = String::new();
    reader.read_line(&mut line).map_err(|e| e.to_string())?;
    // 空请求 = agent 在做「runner 还在不在」的探测，不是错误
    if line.trim().is_empty() {
        return Ok(());
    }
    let req: ExecRequest = serde_json::from_str(line.trim()).map_err(|e| format!("请求解析失败: {e}"))?;

    // L2 防重复执行：同一个 task 只允许一个实例。
    // 用 flock 而不是 pid 文件 —— pid 文件会过时（PID 复用），flock 随进程消亡自动释放。
    let lock_path = state_dir.join(format!("task-{}.lock", req.task_id));
    let lock_file = fs::File::create(&lock_path).map_err(|e| format!("创建锁失败: {e}"))?;
    let rc = unsafe { flock(lock_file.as_raw_fd(), LOCK_EX | LOCK_NB) };
    if rc != 0 {
        let _ = write_msg(
            &mut writer,
            json!({"type":"exit","code":-1,"error":"已有实例在执行这个任务，本次投递被忽略"}),
        );
        return Ok(());
    }

    let timeout_dur = Duration::from_secs(req.timeout_sec.clamp(1, 24 * 3600));
    let (tx, rx) = mpsc::channel::<(String, String)>();

    let spec = req.spec.clone();
    let params = req.params.clone();
    let dry = spec["dry_run"].as_bool().unwrap_or(false);
    let started = Instant::now();

    thread::spawn(move || {
        let mut sink = |stream: &str, line: &str| {
            let _ = tx.send((stream.to_string(), line.to_string()));
        };
        let code = match modules::run(&spec, &params, dry, timeout_dur, &mut sink) {
            Ok(c) => c,
            Err(e) => {
                let _ = tx.send(("err".to_string(), e));
                2
            }
        };
        let _ = tx.send(("__exit__".to_string(), code.to_string()));
    });

    let mut code: i32 = -1;
    let mut seq = 0u64;
    // 外层再加一层超时兜底：执行器内部已经按自己的 deadline 收尾，
    // 这里是防「执行器自己卡死」（比如以后接进来的第三方模块）。
    let outer = timeout_dur + Duration::from_secs(10);
    loop {
        let left = outer.saturating_sub(started.elapsed());
        if left.is_zero() {
            code = 124; // 与 coreutils timeout 一致
            let _ = write_msg(
                &mut writer,
                json!({"type":"log","stream":"err","line":format!("执行超时（{}s），已放弃", req.timeout_sec)}),
            );
            break;
        }
        match rx.recv_timeout(left) {
            Ok((stream, line)) => {
                if stream == "__exit__" {
                    code = line.parse().unwrap_or(1);
                    break;
                }
                seq += 1;
                if write_msg(
                    &mut writer,
                    json!({"type":"log","seq":seq,"stream":stream,"line":line}),
                )
                .is_err()
                {
                    // 对端断了：任务照跑（结果已经落不了地），但别在这里死循环
                    break;
                }
            }
            Err(mpsc::RecvTimeoutError::Timeout) => continue,
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                code = 1;
                break;
            }
        }
    }

    let _ = write_msg(&mut writer, json!({"type":"exit","code":code}));
    let _ = fs::remove_file(&lock_path);
    Ok(())
}

fn write_msg(w: &mut UnixStream, v: serde_json::Value) -> std::io::Result<()> {
    let mut s = serde_json::to_string(&v).unwrap_or_default();
    s.push('\n');
    w.write_all(s.as_bytes())?;
    w.flush()
}
