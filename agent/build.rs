// 把构建标识编进二进制。
//
// CI 里跑的是 `OPS_HUB_BUILD_VERSION="sha-xxxxxxx" cargo build --release`，
// 目的很实际：改代码版本就变，`core_agents.agent_version` 能直接看出机器上的
// agent 到底有没有更新成功 —— 否则永远是 Cargo.toml 里那个手写的 0.1.0。
fn main() {
    let ver = std::env::var("OPS_HUB_BUILD_VERSION").unwrap_or_else(|_| {
        std::env::var("CARGO_PKG_VERSION").unwrap_or_else(|_| "dev".to_string())
    });
    println!("cargo:rustc-env=OPS_HUB_VERSION={ver}");
    println!("cargo:rerun-if-env-changed=OPS_HUB_BUILD_VERSION");
}
