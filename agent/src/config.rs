//! 配置读取：环境变量打底，命令行覆盖（方便临时调试）。
//!

use std::env;
use std::path::PathBuf;
use std::process::exit;

pub const DEFAULT_INTERVAL: u64 = 30;
pub const DEFAULT_STATE_DIR: &str = "/var/lib/ops-hub-agent";

#[derive(Clone, Debug)]
pub struct Config {
    pub server: String,
    /// 加入令牌。只在 enroll 时用一次，之后靠 state.json 里的 agent_id + secret。
    pub token: String,
    pub interval: u64,
    pub state_dir: PathBuf,
    pub once: bool,
}

pub fn load() -> Config {
    let mut server = env::var("OPS_HUB_SERVER").unwrap_or_default();
    let mut token = env::var("OPS_HUB_TOKEN").unwrap_or_default();
    let mut interval = env::var("OPS_HUB_INTERVAL")
        .ok()
        .and_then(|s| s.parse::<u64>().ok())
        .unwrap_or(DEFAULT_INTERVAL);
    let mut state_dir = env::var("OPS_HUB_STATE_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|_| PathBuf::from(DEFAULT_STATE_DIR));
    let mut once = false;

    let args: Vec<String> = env::args().collect();
    let mut i = 1;
    while i < args.len() {
        match args[i].as_str() {
            // 兼容旧 unit 的 ExecStart（自更新不重装 unit，老机器上还写着 --mode agent）。
            // --mode runner 是双进程时代的残留：新二进制只有 agent 形态，收到就提示重装。
            "--mode" if i + 1 < args.len() => {
                if args[i + 1] == "runner" {
                    eprintln!("--mode runner 已废弃：agent/runner 已合并为单进程，请重跑 install.sh 更新 unit");
                    exit(2);
                }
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
            "--once" => {
                once = true;
                i += 1;
            }
            "--version" | "-V" => {
                println!("ops-hub-agent {}", crate::VERSION);
                exit(0);
            }
            "--help" | "-h" => {
                println!(
                    "ops-hub-agent {}\n\n\
                     用法: ops-hub-agent [选项]\n\n\
                       --server URL      平台地址\n  \
                       --token TOKEN     加入令牌（只在首次 enroll 用）\n  \
                       --interval 秒     心跳间隔，默认 30\n\n\
\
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

    let server = server.trim().trim_end_matches('/').to_string();
    if server.is_empty() {
        fail("缺少 --server（或环境变量 OPS_HUB_SERVER）");
    }

    Config {
        server,
        token,
        interval: interval.max(10),
        state_dir,
        once,
    }
}

fn fail(msg: &str) -> ! {
    eprintln!("配置错误: {msg}");
    exit(2);
}
