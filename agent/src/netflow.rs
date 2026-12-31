//! 四元组采集（ADR 0010）。
//!
//! 采集在内核里挂 `raw_tp/inet_sock_set_state`（见 `bpf/netflow.bpf.c`），
//! 本模块负责：加载 BPF 对象 → 在 window_sec 窗口里收 ringbuf 事件 →
//! 按四元组去重 → 输出 `{proto, src, sport, dst, dport, direction, count, ...}`。
//!
//! 为什么这段在 runner 而不是 agent：
//!   - agent 是整机唯一有对外网络面的进程，unit 刻意做成 `ProtectSystem=strict`
//!     + `NoNewPrivileges=true`（见 main.rs 头注释），不能为了观测把它放开；
//!   - runner 本来就 `NoNewPrivileges=no`、可写，且结果只经本地 unix socket
//!     交给 agent 出网；权限边界「有网的不能写、能写的不能连出去」保持不变。
//!   - 代价是 runner 的 unit 要加 `CAP_BPF` / `CAP_PERFMON`（老内核还要
//!     `CAP_SYS_ADMIN`），这写在 install.sh 里，属于 ADR 0010 接受的权衡。

use std::collections::BTreeMap;

use crate::modules::Sink;

pub const PROTO_TCP: u8 = 6;
pub const PROBE_SYN_SENT: u8 = 1;
pub const PROBE_SYN_RECV: u8 = 2;

/// 与 `bpf/netflow.bpf.c` 的 `struct flow_event` 逐字段对应（80 字节，手写偏移
/// 而不是 repr(C) —— 避免 Rust 结构体对齐规则与 C 不一致时出现隐式 padding 误读）。
const EV_LEN: usize = 80;
const OFF_TS: usize = 0;
const OFF_SADDR: usize = 8;
const OFF_DADDR: usize = 24;
const OFF_CGROUP: usize = 40;
const OFF_PID: usize = 48;
const OFF_UID: usize = 52;
const OFF_SPORT: usize = 56;
const OFF_DPORT: usize = 58;
const OFF_FAMILY: usize = 60;
const OFF_PROTO: usize = 61;
const OFF_PROBE: usize = 62;
const OFF_COMM: usize = 64;

#[derive(Debug, Clone)]
pub struct FlowEvent {
    /// 毫秒时间戳。BPF 里 `bpf_ktime_get_ns()` 给的是 CLOCK_MONOTONIC 纳秒，
    /// `parse` 先除成「开机后毫秒」，`collect` 再用 monotonic ↔ wall 的换算把
    /// 它变成 unix 毫秒（跨机器的时钟才对得上）。
    pub ts_ms: u64,
    pub saddr: [u8; 16],
    pub daddr: [u8; 16],
    pub cgroup_id: u64,
    pub pid: u32,
    pub uid: u32,
    pub sport: u16,
    pub dport: u16,
    pub family: u8,
    pub proto: u8,
    pub probe: u8,
    pub comm: String,
}

impl FlowEvent {
    pub fn parse(buf: &[u8]) -> Option<FlowEvent> {
        if buf.len() < EV_LEN {
            return None;
        }
        let mut saddr = [0u8; 16];
        saddr.copy_from_slice(&buf[OFF_SADDR..OFF_SADDR + 16]);
        let mut daddr = [0u8; 16];
        daddr.copy_from_slice(&buf[OFF_DADDR..OFF_DADDR + 16]);
        let comm_raw = &buf[OFF_COMM..OFF_COMM + 16];
        let comm_end = comm_raw.iter().position(|&b| b == 0).unwrap_or(16);
        Some(FlowEvent {
            ts_ms: u64::from_ne_bytes(buf[OFF_TS..OFF_TS + 8].try_into().ok()?) / 1_000_000,
            saddr,
            daddr,
            cgroup_id: u64::from_ne_bytes(buf[OFF_CGROUP..OFF_CGROUP + 8].try_into().ok()?),
            pid: u32::from_ne_bytes(buf[OFF_PID..OFF_PID + 4].try_into().ok()?),
            uid: u32::from_ne_bytes(buf[OFF_UID..OFF_UID + 4].try_into().ok()?),
            sport: u16::from_ne_bytes(buf[OFF_SPORT..OFF_SPORT + 2].try_into().ok()?),
            dport: u16::from_ne_bytes(buf[OFF_DPORT..OFF_DPORT + 2].try_into().ok()?),
            family: buf[OFF_FAMILY],
            proto: buf[OFF_PROTO],
            probe: buf[OFF_PROBE],
            comm: String::from_utf8_lossy(&comm_raw[..comm_end]).to_string(),
        })
    }

    /// 源/目的 IP 文本。IPv4 只用前 4 字节（内核里是网络字节序，直接按字节拼）。
    pub fn ip_text(bytes: &[u8; 16], family: u8) -> String {
        if family == 2 {
            format!("{}.{}.{}.{}", bytes[0], bytes[1], bytes[2], bytes[3])
        } else {
            let mut seg = [0u16; 8];
            for i in 0..8 {
                seg[i] = u16::from_be_bytes([bytes[i * 2], bytes[i * 2 + 1]]);
            }
            std::net::Ipv6Addr::from(seg).to_string()
        }
    }
}

/// 聚合后的一条边。边身份 = (proto, direction, src_ip, dst_ip, dst_port)，
/// **源端口不参与**：出向连接每次重连换临时端口，入向的客户端端口同理 ——
/// 把它放进身份会把「同一条边」拆成 N 行，除了端口全一样。
/// count 的语义因此是「本窗口内该边的连接次数」；src_port 只留首见样本。
#[derive(Debug, Clone)]
pub struct Flow {
    pub proto: &'static str,
    pub direction: &'static str,
    pub src_ip: String,
    /// 首见样本：同一窗口内同一条边的多次连接各用各的临时端口，这里只留第一个。
    pub src_port: u16,
    pub dst_ip: String,
    pub dst_port: u16,
    pub count: u32,
    pub first_seen_ms: u64,
    pub last_seen_ms: u64,
    pub pid: u32,
    pub uid: u32,
    pub comm: String,
    pub cgroup_id: u64,
}

/// 按 (proto, saddr, daddr, dport, direction) 去重聚合 —— 源端口不参与边身份。
pub fn aggregate(events: &[FlowEvent]) -> Vec<Flow> {
    let mut map: BTreeMap<String, Flow> = BTreeMap::new();
    for e in events {
        let (proto, direction) = match e.proto {
            PROTO_TCP => (
                "tcp",
                match e.probe {
                    PROBE_SYN_SENT => "out",
                    PROBE_SYN_RECV => "in",
                    _ => continue,
                },
            ),
            _ => continue,
        };
        let src_ip = FlowEvent::ip_text(&e.saddr, e.family);
        let dst_ip = FlowEvent::ip_text(&e.daddr, e.family);
        let key = format!("{proto}|{src_ip}|{dst_ip}:{}|{direction}", e.dport);
        match map.get_mut(&key) {
            Some(f) => {
                f.count = f.count.saturating_add(1);
                if e.ts_ms < f.first_seen_ms {
                    f.first_seen_ms = e.ts_ms;
                }
                if e.ts_ms > f.last_seen_ms {
                    f.last_seen_ms = e.ts_ms;
                }
            }
            None => {
                map.insert(
                    key,
                    Flow {
                        proto,
                        direction,
                        src_ip,
                        src_port: e.sport,
                        dst_ip,
                        dst_port: e.dport,
                        count: 1,
                        first_seen_ms: e.ts_ms,
                        last_seen_ms: e.ts_ms,
                        pid: e.pid,
                        uid: e.uid,
                        comm: e.comm.clone(),
                        cgroup_id: e.cgroup_id,
                    },
                );
            }
        }
    }
    let mut out: Vec<Flow> = map.into_values().collect();
    out.sort_by(|a, b| b.count.cmp(&a.count));
    out
}

/// 一行的 JSON（compact，体积小到能经 runner 的日志行通道传回）。
pub fn flow_to_json(f: &Flow) -> String {
    // 手拼而不是 serde_json::json!：字段固定、值已知类型，省一层 Value 分配，
    // 也让输出键序稳定（排障时肉眼好对）。
    format!(
        r#"{{"proto":"{}","direction":"{}","src_ip":"{}","src_port":{},"dst_ip":"{}","dst_port":{},"count":{},"first_seen_ms":{},"last_seen_ms":{},"pid":{},"uid":{},"comm":"{}","cgroup_id":{}}}"#,
        f.proto,
        f.direction,
        f.src_ip,
        f.src_port,
        f.dst_ip,
        f.dst_port,
        f.count,
        f.first_seen_ms,
        f.last_seen_ms,
        f.pid,
        f.uid,
        escape(&f.comm),
        f.cgroup_id
    )
}

fn escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' | '\r' | '\t' => out.push(' '),
            c if (c as u32) < 0x20 => out.push(' '),
            c => out.push(c),
        }
    }
    out
}

// ---------------------------------------------------------------------------
// 模块入口：通过 modules.rs 的 module 执行器被 runner 调起。
// ---------------------------------------------------------------------------

/// 读参数 `window_sec`（默认 5，夹在 1..=300）、`max_flows`（默认 2000）。
pub fn parse_opts(params: &BTreeMap<String, String>) -> (u64, usize) {
    let window = params
        .get("window_sec")
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(5)
        .clamp(1, 300);
    let max_flows = params
        .get("max_flows")
        .and_then(|v| v.parse::<usize>().ok())
        .unwrap_or(2000)
        .clamp(1, 10000);
    (window, max_flows)
}

/// module=netflow 的实现：采 window_sec 秒，逐行输出四元组 JSON。
pub fn module(
    params: &BTreeMap<String, String>,
    dry_run: bool,
    out: &mut Sink,
) -> Result<i32, String> {
    let (window, max_flows) = parse_opts(params);
    if dry_run {
        out(
            "info",
            &format!(
                "module=netflow dry_run：将挂载 raw_tp/inet_sock_set_state 采集 {window} 秒（max_flows={max_flows}），不加载 BPF、无副作用"
            ),
        );
        return Ok(0);
    }
    out("info", &format!("module=netflow 开始采集，窗口 {window}s"));
    let flows = collect(window)?;
    let total = flows.len();
    let mut truncated = 0usize;
    for f in flows.iter().take(max_flows) {
        out("out", &flow_to_json(f));
    }
    if total > max_flows {
        truncated = total - max_flows;
    }
    out(
        "info",
        &format!(
            "module=netflow 完成：去重后 {total} 条边，输出 {} 条{}",
            total.min(max_flows),
            if truncated > 0 {
                format!("，因 max_flows 截断 {truncated} 条")
            } else {
                String::new()
            }
        ),
    );
    Ok(0)
}

// ---------------------------------------------------------------------------
// Linux / eBPF 实现
// ---------------------------------------------------------------------------

#[cfg(target_os = "linux")]
pub fn collect(window_sec: u64) -> Result<Vec<Flow>, String> {
    use aya::maps::RingBuf;
    use aya::programs::RawTracePoint;
    use aya::Ebpf;
    use std::time::{Duration, Instant};

    // 编译期已编进二进制的 BPF 对象：CI 里没有 clang/LLVM 的 bpf 后端，
    // 目标机也未必有，所以 .o 随源码提交（见 bpf/Makefile 的生成命令）。
    const OBJ: &[u8] = include_bytes!("../bpf/netflow.bpf.o");

    let mut bpf = Ebpf::load(OBJ).map_err(|e| format!("加载 BPF 对象失败: {e}"))?;
    let prog: &mut RawTracePoint = bpf
        .program_mut("netflow_inet_sock_set_state")
        .ok_or("BPF 对象里没有 netflow_inet_sock_set_state")?
        .try_into()
        .map_err(|e| format!("取程序失败: {e}"))?;
    prog.load().map_err(|e| format!("BPF 程序校验失败: {e}"))?;
    let _link = prog
        .attach("inet_sock_set_state")
        .map_err(|e| format!("挂载 inet_sock_set_state 失败: {e}"))?;

    let map = bpf.take_map("events").ok_or("找不到 events ringbuf")?;
    let mut ring = RingBuf::try_from(map).map_err(|e| format!("打开 ringbuf 失败: {e}"))?;

    // BPF 里用的是 bpf_ktime_get_ns()（CLOCK_MONOTONIC），换算成 unix 毫秒：
    // 跨机器 aggregation 必须用同一个时间轴，否则一台机器的「开机 800 秒」跟
    // 另一台的「开机 900 秒」对不上。
    let offset = mono_to_wall_offset_ms();

    let deadline = Instant::now() + Duration::from_secs(window_sec);
    let mut events: Vec<FlowEvent> = Vec::new();
    // 轮询间隔 20ms：窗口里都是短连接，积在 ringbuf 里延迟消费不丢，
    // 但要尽快取走避免 1MB 环满。aya 的 RingBuf 没有 poll 包装，sleep 轮询即可。
    while Instant::now() < deadline {
        let mut got = false;
        while let Some(item) = ring.next() {
            if let Some(mut ev) = FlowEvent::parse(&item) {
                ev.ts_ms = ev.ts_ms.saturating_add_signed(offset);
                events.push(ev);
            }
            got = true;
        }
        if !got {
            std::thread::sleep(Duration::from_millis(20));
        }
    }
    Ok(aggregate(&events))
}

/// CLOCK_MONOTONIC（毫秒）相对 CLOCK_REALTIME（毫秒）的偏移。`wall - mono`。
///
/// 直接用 libc 的 clock_gettime，不依赖 libc crate 的 feature 对齐 ——
/// 只需要这一个 syscall，写个 extern 更省事（而且两个 target 的 struct 不一样，
/// 用 `[i64;2]` 两层就够：Linux 上 timespec 是 (tv_sec, tv_nsec) 各 64 位）。
#[cfg(target_os = "linux")]
fn mono_to_wall_offset_ms() -> i64 {
    const CLOCK_REALTIME: i32 = 0;
    const CLOCK_MONOTONIC: i32 = 1;

    fn now_ms(clk: i32) -> i64 {
        let mut ts = [0i64; 2];
        let rc = unsafe { libc_clock_gettime(clk, ts.as_mut_ptr() as *mut u8) };
        if rc != 0 {
            return 0;
        }
        ts[0] * 1000 + ts[1] / 1_000_000
    }

    extern "C" {
        #[link_name = "clock_gettime"]
        fn libc_clock_gettime(clk_id: i32, tp: *mut u8) -> i32;
    }

    now_ms(CLOCK_REALTIME) - now_ms(CLOCK_MONOTONIC)
}

#[cfg(not(target_os = "linux"))]
pub fn collect(_window_sec: u64) -> Result<Vec<Flow>, String> {
    Err("netflow 采集仅在 Linux 上可用（当前平台不支持 eBPF）".into())
}

// ---------------------------------------------------------------------------
// agent 侧：经本地 socket 让 runner 采集一次，拿回 JSON 边列表
// ---------------------------------------------------------------------------

/// 一次采集的窗口秒数。60s 是「一个窗口能覆盖 3 次 30s 心跳」的长度，
/// 短连接多的时候也够把重连折叠进 count。
pub const WINDOW_SEC: u64 = 60;

/// 单窗口上报条数上限。不是拍脑袋：一条边 JSON 约 190B，
/// `agentMaxBody` 512KB 上限折下来约 2000 条；超过按 count 截断并报出来。
pub const MAX_FLOWS: usize = 2000;

/// 让 runner 跑一次 `module=netflow`，把 stdout 里的 JSON 行收回来。
///
/// 走的是已有的 unix socket 协议（与下发任务同一条路径），不新增特权面：
/// agent 仍然不碰内核、不出网，eBPF 只在 runner 的进程里加载。
pub fn collect_via_runner(
    sock: &std::path::Path,
    window_sec: u64,
    max_flows: usize,
) -> Result<Vec<serde_json::Value>, String> {
    use std::io::{BufRead, BufReader, Write};
    use std::os::unix::net::UnixStream;

    let mut stream = UnixStream::connect(sock)
        .map_err(|e| format!("连不上 runner（{}）: {e}", sock.display()))?;
    // 窗口 + 30s 余量，与 runner 侧 outer timeout 对齐；避免 runner 卡死时这里永远阻塞。
    let _ = stream.set_read_timeout(Some(std::time::Duration::from_secs(window_sec + 30)));

    let req = serde_json::json!({
        "task_id": format!("netflow-{}", now_ms()),
        "spec": {"module": "netflow"},
        "params": {
            "window_sec": window_sec.to_string(),
            "max_flows": max_flows.to_string(),
        },
        "timeout_sec": window_sec + 20,
    });
    writeln!(stream, "{req}").map_err(|e| format!("写 runner 失败: {e}"))?;

    let mut reader = BufReader::new(stream);
    let mut flows: Vec<serde_json::Value> = Vec::new();
    let mut code = -1i32;
    let mut last_err = String::new();
    let mut line = String::new();
    loop {
        line.clear();
        match reader.read_line(&mut line) {
            Ok(0) => break,
            Ok(_) => {}
            Err(e) => {
                // 超时或对端断开：有已收的边就先用，没有才报错
                last_err = format!("读 runner 失败: {e}");
                break;
            }
        }
        let v: serde_json::Value = match serde_json::from_str(line.trim()) {
            Ok(v) => v,
            Err(_) => continue,
        };
        match v["type"].as_str().unwrap_or_default() {
            "log" => {
                let stream_name = v["stream"].as_str().unwrap_or("out");
                let text = v["line"].as_str().unwrap_or("");
                if stream_name == "out" {
                    if let Ok(f) = serde_json::from_str::<serde_json::Value>(text) {
                        if f.is_object() {
                            flows.push(f);
                        }
                    }
                } else if stream_name == "err" {
                    last_err = text.to_string();
                }
            }
            "exit" => {
                code = v["code"].as_i64().unwrap_or(1) as i32;
                break;
            }
            _ => {}
        }
    }
    if code != 0 && flows.is_empty() {
        return Err(if last_err.is_empty() {
            format!("netflow 采集退出码 {code}")
        } else {
            last_err
        });
    }
    Ok(flows)
}

/// 当前墙上时间（unix 毫秒）。用于合成 task_id 与标记窗口起点（服务端要据此
/// 生成幂等键：同一次上报重试必须落在同一个 window_start 上）。
pub fn now_ms() -> u64 {
    use std::time::{SystemTime, UNIX_EPOCH};
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or(0)
}

// ---------------------------------------------------------------------------
// 测试
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;

    fn ev(probe: u8, s: [u8; 4], sp: u16, d: [u8; 4], dp: u16) -> FlowEvent {
        let mut saddr = [0u8; 16];
        saddr[..4].copy_from_slice(&s);
        let mut daddr = [0u8; 16];
        daddr[..4].copy_from_slice(&d);
        FlowEvent {
            ts_ms: 100,
            saddr,
            daddr,
            cgroup_id: 42,
            pid: 7,
            uid: 0,
            sport: sp,
            dport: dp,
            family: 2,
            proto: PROTO_TCP,
            probe,
            comm: "curl".into(),
        }
    }

    #[test]
    fn parse_and_aggregate_dedup() {
        let e = ev(PROBE_SYN_SENT, [10, 244, 3, 17], 51234, [10, 96, 45, 10], 6379);
        // 按 field 偏移写一遍字节流，验证 parse 与 bpf C 结构一致
        let mut buf = [0u8; EV_LEN];
        buf[OFF_TS..OFF_TS + 8].copy_from_slice(&100_000_000u64.to_ne_bytes());
        buf[OFF_SADDR..OFF_SADDR + 4].copy_from_slice(&[10, 244, 3, 17]);
        buf[OFF_DADDR..OFF_DADDR + 4].copy_from_slice(&[10, 96, 45, 10]);
        buf[OFF_CGROUP..OFF_CGROUP + 8].copy_from_slice(&42u64.to_ne_bytes());
        buf[OFF_PID..OFF_PID + 4].copy_from_slice(&7u32.to_ne_bytes());
        buf[OFF_SPORT..OFF_SPORT + 2].copy_from_slice(&51234u16.to_ne_bytes());
        buf[OFF_DPORT..OFF_DPORT + 2].copy_from_slice(&6379u16.to_ne_bytes());
        buf[OFF_FAMILY] = 2;
        buf[OFF_PROTO] = PROTO_TCP;
        buf[OFF_PROBE] = PROBE_SYN_SENT;
        buf[OFF_COMM..OFF_COMM + 4].copy_from_slice(b"curl");

        let p = FlowEvent::parse(&buf).unwrap();
        assert_eq!(p.pid, 7);
        assert_eq!(p.sport, 51234);
        assert_eq!(p.dport, 6379);
        assert_eq!(p.comm, "curl");

        let mut e2 = e.clone();
        e2.ts_ms = 200;
        let flows = aggregate(&[e, e2, ev(PROBE_SYN_RECV, [10, 244, 3, 17], 8080, [10, 96, 1, 2], 54321)]);
        assert_eq!(flows.len(), 2);
        // 同四元组同方向两条事件折叠成 count=2
        let out = flows.iter().find(|f| f.direction == "out").unwrap();
        assert_eq!(out.count, 2);
        assert_eq!(out.dst_port, 6379);
        assert_eq!(out.first_seen_ms, 100);
        assert_eq!(out.last_seen_ms, 200);
    }

    #[test]
    fn reconnect_folds_into_one_edge() {
        // 重连换临时端口：边身份不含源端口，两条事件折叠成 count=2，
        // src_port 留首见样本 —— 这是「边」语义的核心断言。
        let e1 = ev(PROBE_SYN_SENT, [10, 0, 0, 1], 51234, [10, 96, 0, 10], 3306);
        let mut e2 = e1.clone();
        e2.ts_ms = 1000;
        e2.sport = 51235; // 重连后的新临时端口
        let flows = aggregate(&[e1, e2]);
        assert_eq!(flows.len(), 1);
        assert_eq!(flows[0].count, 2);
        assert_eq!(flows[0].src_port, 51234);
        assert_eq!(flows[0].first_seen_ms, 100);
        assert_eq!(flows[0].last_seen_ms, 1000);
    }

    #[test]
    fn ipv6_text() {
        let mut b = [0u8; 16];
        b[0] = 0xfd;
        b[15] = 1;
        assert_eq!(FlowEvent::ip_text(&b, 10), "fd00::1");
    }
}
