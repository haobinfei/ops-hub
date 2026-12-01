// ops-hub 服务器 agent
//
// 只做一件事：把这台机器的身份和规格报给平台，然后定期心跳。
// 不做监控采集（那是 node_exporter 的活），不执行命令（那是另一回事）。
//
// 为什么要 agent 而不是让平台主动发现：catalog 靠 k8s 标签，只能覆盖集群内的
// 对象；物理机、VM、集群外的机器永远不会出现在 kube_node_info 里。agent 由
// 机器自己上报，不依赖平台能不能"看到"它。
//
// 设计取向：
//   - 静态二进制（musl），拷上去就能跑，不装运行时
//   - 依赖只有 ureq + serde，编译产物小、审计简单
//   - 配置读环境变量（systemd Environment），也支持命令行覆盖（调试用）
//   - 上报失败只打日志、不退出 —— 网络抖动不该让服务反复重启

mod update;

use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::fs;
use std::net::UdpSocket;
use std::process::exit;
use std::thread::sleep;
use std::time::Duration;

// 版本号优先用 CI 注入的构建标识（sha-xxxxxxx），回落到 Cargo 版本。
// 用 git sha 而不是 semver：改代码就要能看出变化，靠人记得升版本号迟早忘。
const VERSION: &str = match option_env!("OPS_HUB_BUILD_VERSION") {
    Some(v) => v,
    None => env!("CARGO_PKG_VERSION"),
};
const DEFAULT_INTERVAL: u64 = 60;

#[derive(Debug)]
struct Config {
    server: String,
    token: String,
    interval: u64,
}

impl Config {
    /// 从环境变量 + 命令行读配置。命令行优先（方便临时调试）。
    fn load() -> Result<Config, String> {
        let mut server = std::env::var("OPS_HUB_SERVER").unwrap_or_default();
        let mut token = std::env::var("OPS_HUB_TOKEN").unwrap_or_default();
        let mut interval = std::env::var("OPS_HUB_INTERVAL")
            .ok()
            .and_then(|s| s.parse::<u64>().ok())
            .unwrap_or(DEFAULT_INTERVAL);

        let args: Vec<String> = std::env::args().collect();
        let mut i = 1;
        while i < args.len() {
            match args[i].as_str() {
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
                "--version" | "-V" => {
                    println!("ops-hub-agent {VERSION}");
                    exit(0);
                }
                "--help" | "-h" => {
                    println!(
                        "ops-hub-agent {VERSION}\n\n\
                         用法: ops-hub-agent [--server URL] [--token TOKEN] [--interval 秒]\n\
                         环境变量: OPS_HUB_SERVER / OPS_HUB_TOKEN / OPS_HUB_INTERVAL"
                    );
                    exit(0);
                }
                other => {
                    return Err(format!("未知参数: {other}（--help 看用法）"));
                }
            }
        }

        let server = server.trim().trim_end_matches('/').to_string();
        if server.is_empty() {
            return Err("缺少 --server（或环境变量 OPS_HUB_SERVER）".into());
        }
        if token.is_empty() {
            return Err("缺少 --token（或环境变量 OPS_HUB_TOKEN）".into());
        }
        Ok(Config { server, token, interval: interval.max(10) })
    }
}

#[derive(Serialize)]
struct Register {
    hostname: String,
    ip: String,
    os: String,
    kernel: String,
    arch: String,
    cpu_cores: u32,
    mem_bytes: u64,
    mem_used_bytes: u64,
    labels: BTreeMap<String, String>,
    agent_version: String,
}

/// 读一个小文本文件并去掉首尾空白。
fn read_trim(path: &str) -> String {
    fs::read_to_string(path)
        .map(|s| s.trim().to_string())
        .unwrap_or_default()
}

/// 从 /etc/os-release 取 PRETTY_NAME。
fn os_name() -> String {
    let raw = fs::read_to_string("/etc/os-release").unwrap_or_default();
    for line in raw.lines() {
        if let Some(v) = line.strip_prefix("PRETTY_NAME=") {
            return v.trim_matches('"').to_string();
        }
    }
    String::new()
}

/// 从 /proc/meminfo 读一个 KB 字段并转成字节。
fn meminfo_bytes(key: &str) -> u64 {
    let raw = fs::read_to_string("/proc/meminfo").unwrap_or_default();
    for line in raw.lines() {
        if let Some(rest) = line.strip_prefix(key) {
            if let Some(kb) = rest.split_whitespace().next().and_then(|v| v.parse::<u64>().ok()) {
                return kb * 1024;
            }
        }
    }
    0
}

/// 内存用量 = MemTotal - MemAvailable。
///
/// 用 MemAvailable 而不是 MemFree：后者不含可回收的 page cache，
/// 在跑着服务的机器上会虚高到 95%+，看起来像内存告警。
fn mem_used() -> u64 {
    let total = meminfo_bytes("MemTotal:");
    let avail = meminfo_bytes("MemAvailable:");
    total.saturating_sub(avail)
}

/// 数 /proc/cpuinfo 里 processor 行。
fn cpu_cores() -> u32 {
    let raw = fs::read_to_string("/proc/cpuinfo").unwrap_or_default();
    raw.lines().filter(|l| l.starts_with("processor")).count() as u32
}

/// 拿本机出口 IP：UDP connect 只查路由表、不发包，
/// 比解析 `ip addr` 稳（不用 shell，也不用假设哪块网卡是主用的）。
fn local_ip(server: &str) -> String {
    if let Ok(sock) = UdpSocket::bind("0.0.0.0:0") {
        let host = server
            .trim_start_matches("https://")
            .trim_start_matches("http://")
            .split('/')
            .next()
            .unwrap_or("")
            .to_string();
        // 端口要跟着 scheme 走：内网安装常是 http://IP（不带端口），
        // 一律拼 443 会连到没监听的地方，拿不到 IP，上报的 ip 就是空的。
        let probe = if host.contains(':') {
            host
        } else if server.starts_with("https://") {
            format!("{host}:443")
        } else {
            format!("{host}:80")
        };
        if sock.connect(probe).is_ok() {
            if let Ok(addr) = sock.local_addr() {
                return addr.ip().to_string();
            }
        }
    }
    String::new()
}

/// 日志里只打 short sha 的前 12 位，别把整串塞满一行。
fn short(sha: &str) -> &str {
    sha.get(..12).unwrap_or(sha)
}

fn collect(server: &str) -> Register {
    // 允许运维在机器上放一个标签文件，覆盖/补充自报标签
    let mut labels = BTreeMap::new();
    if let Ok(raw) = fs::read_to_string("/etc/ops-hub-agent.labels") {
        for line in raw.lines() {
            let line = line.trim();
            if line.is_empty() || line.starts_with('#') {
                continue;
            }
            if let Some((k, v)) = line.split_once('=') {
                labels.insert(k.trim().to_string(), v.trim().to_string());
            }
        }
    }

    Register {
        hostname: read_trim("/proc/sys/kernel/hostname"),
        ip: local_ip(server),
        os: os_name(),
        kernel: read_trim("/proc/sys/kernel/osrelease"),
        arch: std::env::consts::ARCH.to_string(),
        cpu_cores: cpu_cores(),
        mem_bytes: meminfo_bytes("MemTotal:"),
        mem_used_bytes: mem_used(),
        labels,
        agent_version: VERSION.to_string(),
    }
}

/// 平台下发的更新指令。sha256 是按本机架构选好的那一个。
#[derive(Deserialize, Default)]
struct UpdateInfo {
    #[serde(default)]
    enabled: bool,
    #[serde(default)]
    sha256: String,
    #[serde(default)]
    url: String,
}

#[derive(Deserialize, Default)]
struct RegisterResp {
    #[serde(default)]
    update: Option<UpdateInfo>,
}

fn report(cfg: &Config, info: &Register) -> Result<RegisterResp, String> {
    // ⚠️ 临时实验：故意打成不存在的路径，验证「更新失败自动回滚」。
    // 下一次提交会改回来。
    let url = format!("{}/api/v1/agents/register-BROKEN-EXPERIMENT", cfg.server);
    let resp = ureq::post(&url)
        .set("Content-Type", "application/json")
        .set("X-Agent-Token", &cfg.token)
        .timeout(Duration::from_secs(15))
        .send_json(info);

    match resp {
        Ok(r) if r.status() == 200 => Ok(r.into_json::<RegisterResp>().unwrap_or_default()),
        Ok(r) => Err(format!("平台返回 {}", r.status())),
        Err(ureq::Error::Status(code, r)) => {
            let body = r.into_string().unwrap_or_default();
            Err(format!("平台返回 {code}: {body}"))
        }
        Err(e) => Err(format!("请求失败: {e}")),
    }
}

fn main() {
    let cfg = match Config::load() {
        Ok(c) => c,
        Err(e) => {
            eprintln!("配置错误: {e}");
            exit(2);
        }
    };

    eprintln!(
        "ops-hub-agent {VERSION} 启动：server={} interval={}s hostname={}",
        cfg.server,
        cfg.interval,
        read_trim("/proc/sys/kernel/hostname")
    );

    // 自更新状态：pending 表示「刚换上的版本还没上报成功确认过」，
    // 连续失败到阈值就回滚（见 update::rollback）。
    let mut st = update::State::load();
    let self_sha = update::sha256_of(&update::self_path()).unwrap_or_default();
    st.drop_stale_pending(&self_sha);

    // 换上后超时仍未上报成功 —— 多半是「启动即崩」，靠上报失败次数抓不到
    // （计数器在内存里，每次重启归零）。退回旧版本，否则会无限重启直到失联。
    if let Some(bad) = st.stale_pending() {
        update::rollback(&mut st, &bad, "换上后 5 分钟内未上报成功");
    }

    if st.has_pending() {
        eprintln!("新版本 {} 待确认：上报成功后即生效", short(&self_sha));
    }

    let mut ok_before = false;
    let mut fails: u32 = 0;
    loop {
        let info = collect(&cfg.server);
        match report(&cfg, &info) {
            Ok(resp) => {
                // 只在「失败→成功」的翻转点打，正常心跳不刷屏
                if !ok_before {
                    eprintln!("已注册/心跳成功：{} ({})", info.hostname, info.ip);
                }
                ok_before = true;
                fails = 0;

                // 上报成功 = 这个版本是活的，确认掉 pending
                st.confirm();

                // 检查更新
                if let Some(u) = resp.update {
                    let want = u.sha256.trim();
                    if u.enabled && !want.is_empty() && want != self_sha && !st.is_blocked(want) {
                        eprintln!("发现新版本 {}（当前 {}），准备更新", short(want), short(&self_sha));
                        // 错开各机器的更新时刻，避免同时重启
                        sleep(Duration::from_secs(update::stagger_delay()));
                        match update::apply(&u.url, want) {
                            Ok(()) => {
                                st.mark_pending(want);
                                eprintln!("更新完成，退出让 systemd 拉起新版本");
                                exit(0);
                            }
                            Err(e) => eprintln!("更新失败，保持当前版本: {e}"),
                        }
                    }
                }
            }
            Err(e) => {
                fails += 1;
                // 首次失败立刻打；持续失败每 10 次（约 10 分钟）提醒一次
                if ok_before || fails % 10 == 1 {
                    eprintln!("上报失败（连续 {fails} 次）: {e}");
                }
                ok_before = false;

                // 新版本换上来后一直上报不成功 —— 大概率是它坏了，退回旧版。
                // 这里退出，systemd 用 .prev 重新拉起。
                if fails >= update::ROLLBACK_AFTER_FAILS && st.has_pending() {
                    update::rollback(&mut st, &self_sha, &format!("连续 {fails} 次上报失败"));
                }
            }
        }
        sleep(Duration::from_secs(cfg.interval));
    }
}
