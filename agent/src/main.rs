//! ops-hub 服务器 agent（单进程）。
//!
//! 心跳 / 取任务 / 执行器 / 四元组采集都在这一个进程里（ADR 0010 追记：
//! 原 agent+runner 双进程已合并 —— 双进程的安全隔离换来的自更新错位、
//! 双 unit 权限与启动时序摩擦大于收益）。

mod agent;
mod config;
mod hmac;
mod hostinfo;
mod http;
mod modules;
mod netflow;
mod state;
mod update;

/// 构建标识。CI 通过 OPS_HUB_BUILD_VERSION 注入 sha-xxxxxxx（见 build.rs），
/// 本地构建回落到 Cargo.toml 的版本号。
pub const VERSION: &str = env!("OPS_HUB_VERSION");

fn main() {
    let cfg = config::load();
    agent::run(cfg);
}
