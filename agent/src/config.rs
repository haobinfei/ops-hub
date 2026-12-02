//! 配置读取：环境变量打底，命令行覆盖（方便临时调试）。
//!
//! 一个二进制两个角色，靠 `--mode` 区分：
//!   agent  —— 有网、只读沙箱，只做心跳/取任务/回传
//!   runner —— 禁网、可写，真正执行

use std::env;
use std::path::PathBuf;
use std::process::exit;

pub const DEFAULT_INTERVAL: u64 = 30;
pub const DEFAULT_STATE_DIR: &str = "/var/lib/ops-hub-agent";

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Mode {
    Agent,
    Runner,
}

#[derive(Clone, Debug)]
pub struct Config {
    pub mode: Mode,
    pub server: String,
    /// 加入令牌。只在 enroll 时用一次，之后靠 state.json 里的 agent_id + secret。
    pub token: String,
    pub interval: u64,
    pub state_dir: PathBuf,
    /// agent ↔ runner 的本地 socket。放 state_dir 下而不是 /run：
    /// 两个 unit 都声明了 StateDirectory，不需要为 /run 的启停顺序操心。
    pub sock: PathBuf,
    pub once: bool,
}

pub fn load() -> Config {
    let mut mode = match env::var("OPS_HUB_MODE").unwrap_or_default().as_str() {
        "runner" => Mode::Runner,
        _ => Mode::Agent,
    };
    let mut server = env::var("OPS_HUB_SERVER").unwrap_or_default();
    let mut token = env::var("OPS_HUB_TOKEN").unwrap_or_default();
    let mut interval = env::var("OPS_HUB_INTERVAL")
        .ok()
        .and_then(|s| s.parse::<u64>().ok())
        .unwrap_or(DEFAULT_INTERVAL);
    let mut state_dir = env::var("OPS_HUB_STATE_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|_| PathBuf::from(DEFAULT_STATE_DIR));
    let mut sock: Option<PathBuf> = env::var("OPS_HUB_SOCK").ok().map(PathBuf::from);
    let mut once = false;

    let args: Vec<String> = env::args().collect();
    let mut i = 1;
    while i < args.len() {
        match args[i].as_str() {
            "--mode" if i + 1 < args.len() => {
                mode = match args[i + 1].as_str() {
                    "runner" => Mode::Runner,
                    "agent" => Mode::Agent,
                    other => fail(&format!("--mode 只能是 agent 或 runner，收到 {other}")),
                };
                i += 2;
            }
            "--server" if i + 1 < args.len() => {
                server = args[i + 1].clone();
                i += 2;
            }
            "--token" if i + 1 < args.len() => {
                token = args[i + 1].clone();
                i += 2;
            }
            "--interval" if i + 1 < args.len() => {
                interval = args[i + 1].parse().unwrap_or(DEFAULT_INTERVAL);
                i += 2;
            }
            "--state-dir" if i + 1 < args.len() => {
                state_dir = PathBuf::from(&args[i + 1]);
                i += 2;
            }
            "--sock" if i + 1 < args.len() => {
                sock = Some(PathBuf::from(&args[i + 1]));
                i += 2;
            }
            "--once" => {
                once = true;
                i += 1;
            }
            "--version" | "-V" => {
                println!("ops-hub-agent {} ({:?})", crate::VERSION, mode);
                exit(0);
            }
            "--help" | "-h" => {
                println!(
                    "ops-hub-agent {}\n\n\
                     用法: ops-hub-agent [--mode agent|runner] [选项]\n\n\
                     agent:\n  \
                       --server URL      平台地址\n  \
                       --token TOKEN     加入令牌（只在首次 enroll 用）\n  \
                       --interval 秒     心跳间隔，默认 30\n\n\
                     runner:\n  \
                       --sock PATH       agent 连过来的本地 socket\n\n\
                     通用:\n  \
                       --state-dir PATH  状态目录，默认 {DEFAULT_STATE_DIR}\n  \
                       --once            只跑一轮就退出（调试用）",
                    crate::VERSION
                );
                exit(0);
            }
            other => fail(&format!("未知参数: {other}（--help 看用法）")),
        }
    }

    if sock.is_none() {
        sock = Some(state_dir.join("exec.sock"));
    }

    let server = server.trim().trim_end_matches('/').to_string();
    if mode == Mode::Agent && server.is_empty() {
        fail("缺少 --server（或环境变量 OPS_HUB_SERVER）");
    }

    Config {
        mode,
        server,
        token,
        interval: interval.max(10),
        state_dir,
        sock: sock.unwrap(),
        once,
    }
}

fn fail(msg: &str) -> ! {
    eprintln!("配置错误: {msg}");
    exit(2);
}
