//! 内置模块与脚本执行器。
//!
//! 「能执行什么」只有两类，都由服务端的模板定义，agent 不接受任何未声明的动作：
//!   module —— 编译进二进制的固定动作，参数结构化，强制实现 dry-run
//!   shell  —— 模板里写死的一段脚本；参数走**环境变量**，不做字符串拼接
//!
//! 为什么参数走环境变量：拼 `sh -c "... {{prefix}} ..."` 等于把注入面直接交给
//! 提交作业的人。环境变量不参与 shell 解析，脚本里用 `$OPSHUB_PREFIX` 取，
//! 值里有引号、分号、反引号都只是普通字符。
//!
//! 这也是这套设计和 SSH 的区别：平台能下发的只有「模板里写好的那几个动作」，
//! 而不是一段任意命令。

use std::collections::BTreeMap;
use std::io::{BufRead, BufReader, Read};
use std::os::unix::process::ExitStatusExt;
use std::process::{Command, Stdio};
use std::sync::mpsc;
use std::thread;
use std::time::{Duration, Instant};

extern "C" {
    fn setsid() -> i32;
    fn kill(pid: i32, sig: i32) -> i32;
}
const SIGKILL: i32 = 9;

/// 输出回调：stream 是 out / err / info / ok。
pub type Sink<'a> = dyn FnMut(&str, &str) + 'a;

/// 声明本 agent 支持哪些执行器。服务端只派这里有的，滚动升级时不会派错。
pub fn capabilities() -> Vec<String> {
    let mut v = vec!["module".to_string(), "shell".to_string()];
    for name in list() {
        v.push(format!("module:{name}"));
    }
    v
}

pub fn list() -> Vec<&'static str> {
    vec!["echo", "netflow"]
}

/// 执行一个任务。返回退出码。
///
/// `dry_run` 为真时**任何执行器都不许产生副作用** —— 这是审批人敢签字的前提。
pub fn run(
    spec: &serde_json::Value,
    params: &BTreeMap<String, String>,
    dry_run: bool,
    timeout: Duration,
    out: &mut Sink,
) -> Result<i32, String> {
    if let Some(name) = spec["module"].as_str() {
        return match name {
            "echo" => echo(params, dry_run, out),
            "netflow" => crate::netflow::module(params, dry_run, out),
            other => Err(format!("未知模块: {other}")),
        };
    }
    if let Some(script) = spec["script"].as_str() {
        return shell(script, params, dry_run, timeout, out);
    }
    Err("spec 里既没有 module 也没有 script".into())
}

/// echo：把参数原样打回来，用来验证下发链路。
fn echo(params: &BTreeMap<String, String>, dry_run: bool, out: &mut Sink) -> Result<i32, String> {
    out("info", &format!("module=echo dry_run={dry_run}"));
    if params.is_empty() {
        out("out", "（没有参数）");
    }
    for (k, v) in params {
        out("out", &format!("{k}={v}"));
    }
    out("ok", "echo 完成，未做任何修改");
    Ok(0)
}

/// 参数名转环境变量名：只留 [A-Z0-9_]，避免非法标识符。
fn env_name(k: &str) -> String {
    let mut s = String::with_capacity(k.len() + 7);
    s.push_str("OPSHUB_");
    for c in k.chars() {
        if c.is_ascii_alphanumeric() {
            s.push(c.to_ascii_uppercase());
        } else {
            s.push('_');
        }
    }
    s
}

fn shell(
    script: &str,
    params: &BTreeMap<String, String>,
    dry_run: bool,
    timeout: Duration,
    out: &mut Sink,
) -> Result<i32, String> {
    if script.trim().is_empty() {
        return Err("模板里的脚本是空的".into());
    }

    if dry_run {
        out("info", "dry-run：不执行，只列出将要跑的内容");
        for line in script.lines() {
            out("out", line);
        }
        for (k, v) in params {
            out("out", &format!("{}={}", env_name(k), v));
        }
        out("ok", "dry-run 结束，未做任何修改");
        return Ok(0);
    }

    let mut cmd = Command::new("/bin/sh");
    cmd.arg("-c")
        .arg(script)
        .env(
            "PATH",
            "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        )
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    for (k, v) in params {
        cmd.env(env_name(k), v);
    }

    // 自成会话：超时时可以整组收掉。否则 `sh -c "a; b"` 杀掉 sh 会留下 b 还在跑。
    unsafe {
        use std::os::unix::process::CommandExt;
        cmd.pre_exec(|| {
            if setsid() == -1 {
                return Err(std::io::Error::last_os_error());
            }
            Ok(())
        });
    }

    let mut child = cmd.spawn().map_err(|e| format!("启动脚本失败: {e}"))?;
    let pid = child.id() as i32;

    // 两个流各自一个读线程，统一汇到一个 channel；主线程负责输出和超时。
    let (tx, rx) = mpsc::channel::<(&'static str, String)>();
    let outs: [(&'static str, Option<Box<dyn Read + Send>>); 2] = [
        ("out", child.stdout.take().map(|s| Box::new(s) as Box<dyn Read + Send>)),
        ("err", child.stderr.take().map(|s| Box::new(s) as Box<dyn Read + Send>)),
    ];
    for (stream, pipe) in outs {
        if let Some(pipe) = pipe {
            let tx = tx.clone();
            thread::spawn(move || {
                for line in BufReader::new(pipe).lines().map_while(Result::ok) {
                    if tx.send((stream, line)).is_err() {
                        break;
                    }
                }
            });
        }
    }
    drop(tx);

    let deadline = Instant::now() + timeout;
    loop {
        let left = deadline.saturating_duration_since(Instant::now());
        if left.is_zero() {
            unsafe {
                kill(-pid, SIGKILL); // 负 pid = 整个进程组
            }
            let _ = child.kill();
            out(
                "err",
                &format!("执行超时（{}s），已终止进程组", timeout.as_secs()),
            );
            return Ok(124); // 与 coreutils timeout 一致
        }
        match rx.recv_timeout(left) {
            Ok((stream, line)) => out(stream, &line),
            Err(mpsc::RecvTimeoutError::Timeout) => continue,
            Err(mpsc::RecvTimeoutError::Disconnected) => break,
        }
    }

    let status = child.wait().map_err(|e| format!("等待进程结束失败: {e}"))?;
    let code = status
        .code()
        .unwrap_or_else(|| 128 + status.signal().unwrap_or(0));
    Ok(code)
}
