//! 主机事实采集。
//!
//! 只采「注册/心跳要用的那几项」，不做监控采集 —— CPU 曲线、磁盘 IO 那些是
//! node_exporter 的地盘。这里多采一样，就多一份跟 Grafana 对不上的口径。

use serde::Serialize;
use std::collections::BTreeMap;
use std::fs;
use std::net::UdpSocket;

#[derive(Serialize)]
pub struct Register {
    pub hostname: String,
    pub ip: String,
    pub os: String,
    pub kernel: String,
    pub arch: String,
    pub cpu_cores: u32,
    pub mem_bytes: u64,
    pub mem_used_bytes: u64,
    pub labels: BTreeMap<String, String>,
    pub agent_version: String,
    pub capabilities: Vec<String>,
    pub max_parallel: u32,
}

/// 读一个小文本文件并去掉首尾空白。
fn read_trim(path: &str) -> String {
    fs::read_to_string(path)
        .map(|s| s.trim().to_string())
        .unwrap_or_default()
}

fn os_name() -> String {
    let raw = fs::read_to_string("/etc/os-release").unwrap_or_default();
    for line in raw.lines() {
        if let Some(v) = line.strip_prefix("PRETTY_NAME=") {
            return v.trim_matches('"').to_string();
        }
    }
    String::new()
}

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
pub fn mem_used() -> u64 {
    let total = meminfo_bytes("MemTotal:");
    let avail = meminfo_bytes("MemAvailable:");
    total.saturating_sub(avail)
}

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
        let probe = if host.contains(':') {
            host
        } else {
            format!("{host}:443")
        };
        if sock.connect(probe).is_ok() {
            if let Ok(addr) = sock.local_addr() {
                return addr.ip().to_string();
            }
        }
    }
    String::new()
}

pub fn collect(server: &str) -> Register {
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
        agent_version: crate::VERSION.to_string(),
        capabilities: crate::modules::capabilities(),
        max_parallel: 1,
    }
}

pub fn hostname() -> String {
    read_trim("/proc/sys/kernel/hostname")
}
