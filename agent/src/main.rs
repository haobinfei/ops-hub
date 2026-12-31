//! ops-hub 服务器 agent。
//!
//! 一个二进制、两个角色（`--mode agent|runner`）：
//!
//!   agent   心跳 + 长轮询 + 日志回传。跑在只读沙箱里，有网但不能改系统。
//!   runner  接收执行请求并真正跑模块。禁网、可写。
//!
//! 为什么拆两个进程：systemd 的沙箱作用于整个 cgroup，agent fork 出来的子进程
//! 会**继承全部限制**（`ProtectSystem=strict` 下连 /etc 都写不了）。而 agent 是
//! 整机唯一有对外网络面的进程，绝不能为了能执行就把它放开 —— 那是拿「agent 被
//! 攻破后能不能接管机器」换「作业能不能改配置」。
//!
//! 拆开之后：有网的不能写，能写的不能连出去，中间只隔一条本地 socket。

mod agent;
mod config;
mod hmac;
mod hostinfo;
mod http;
mod modules;
mod netflow;
mod runner;
mod state;
mod update;

/// 构建标识。CI 通过 OPS_HUB_BUILD_VERSION 注入 sha-xxxxxxx（见 build.rs），
/// 本地构建回落到 Cargo.toml 的版本号。
pub const VERSION: &str = env!("OPS_HUB_VERSION");

fn main() {
    let cfg = config::load();
    match cfg.mode {
        config::Mode::Agent => agent::run(cfg),
        config::Mode::Runner => runner::run(cfg),
    }
}
