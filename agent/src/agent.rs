//! agent：单进程形态（ADR 0010 追记：合并 runner）。
//!
//! 四条线程各管一件事，**心跳必须独立**：
//! 长作业跑 10 分钟期间心跳不能停，否则 3 分钟判离线 → 任务被重派 →
//! 同一台机器可能跑两遍。这是这类系统最常见的事故。
//!
//!   heartbeat  每 interval 秒：主机信息 + 「我在跑什么」（reaper 的判断依据）
//!   poll       主线程长轮询取任务，派给 exec 线程
//!   exec       每个任务一个线程，进程内跑模块并批量回传日志
//!   netflow    每 60s 进程内采一批四元组并上报（ADR 0010）
//!
//! 为什么从 agent+runner 双进程合并成单进程（2026-12-31，用户拍板取消安全分离）：
//! 双进程的安全模型（有网的不能写、能写的不能连出去）换来的运维摩擦大于收益
//! —— 自更新只重启 agent、runner 跑着旧二进制（BPF 修复发不下去）；两个 unit
//! 的权限要分开调；两个服务启动时序不保证谁先就绪。合并后自更新 = 单进程
//! 整体重启，权限一处声明，无进程间时序。代价（已接受）：执行器 shell 与有网
//! 的进程同住。下发面没有变化：能跑的只有编译进二进制的模块 + 模板里写死的
//! 脚本，不是任意命令。

use std::collections::BTreeSet;
use std::sync::mpsc;
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use serde::Deserialize;
use serde_json::{json, Value};

use crate::config::Config;
use crate::hostinfo;
use crate::http::{self, Client};
use crate::modules;
use crate::netflow;
use crate::state::{State, Store};
use crate::update;

#[derive(Deserialize, Clone)]
struct Task {
    id: String,
    #[serde(default)]
    title: String,
    #[serde(default)]
    spec: Value,
    #[serde(default)]
    params: Value,
    #[serde(default = "default_timeout")]
    timeout_sec: u64,
}

fn default_timeout() -> u64 {
    300
}

pub fn run(cfg: Config) {
    let store = match Store::new(&cfg.state_dir) {
        Ok(s) => s,
        Err(e) => {
            eprintln!("{e}");
            std::process::exit(2);
        }
    };

    let mut st = store.load();
    if st.agent_id.is_empty() || st.secret.is_empty() {
        if let Err(e) = enroll(&cfg, &store, &mut st) {
            eprintln!("登记失败: {e}");
            if cfg.once {
                std::process::exit(1);
            }
        }
    }
    if st.agent_id.is_empty() {
        // 没有凭据就什么也做不了，退回一分钟重试（网络恢复后自己会好）
        eprintln!("尚未登记成功，60 秒后重试");
        thread::sleep(Duration::from_secs(60));
        std::process::exit(1);
    }

    let client = match Client::new(&cfg.server, &st.agent_id, &st.secret) {
        Ok(c) => Arc::new(c),
        Err(e) => {
            eprintln!("凭据不可用: {e}");
            std::process::exit(2);
        }
    };
    let store = Arc::new(store);
    let running: Arc<Mutex<BTreeSet<String>>> = Arc::new(Mutex::new(BTreeSet::new()));
    let cancels: Arc<Mutex<BTreeSet<String>>> = Arc::new(Mutex::new(BTreeSet::new()));
    // 平台侧的四元组采集开关（心跳下发）。初始 false：拿不到明确指令就不采。
    let netflow_on: Arc<std::sync::atomic::AtomicBool> =
        Arc::new(std::sync::atomic::AtomicBool::new(false));

    eprintln!(
        "ops-hub-agent {} 启动：server={} interval={}s host={} caps={:?}",
        crate::VERSION,
        cfg.server,
        cfg.interval,
        hostinfo::hostname(),
        capabilities()
    );

    // 心跳线程
    {
        let client = client.clone();
        let running = running.clone();
        let cancels = cancels.clone();
        let interval = cfg.interval;
        let cfg2 = cfg.clone();
        let hb_store = store.clone();
        let netflow_on = netflow_on.clone();
        thread::spawn(move || {
            // 自更新的安全网：新版本换上后如果一直上报不成功，就退回旧版。
            // 「检查有没有新版本可装」要服务端在心跳里下发更新信息，目前还没有，
            // 所以这里只守「换上去了但起不来」这一半 —— 那一半才是会让机器失联的。
            let mut up = update::State::load();
            let self_sha = update::sha256_of(&update::self_path()).unwrap_or_default();
            up.drop_stale_pending(&self_sha);
            if let Some(bad) = up.stale_pending() {
                update::rollback(&mut up, &bad, "换上后 5 分钟内未上报成功");
            }

            let mut fails: u32 = 0;
            let mut last_update_fail: Option<(String, Instant)> = None;
            loop {
                match heartbeat(&client, &running, &cancels) {
                    Ok(fx) => {
                        fails = 0;
                        up.confirm();
                        // 平台的全局采集开关随心跳下来（ADR 0010）。心跳失败时不清零，
                        // 让采集线程按上一轮的值走 —— 开关抖动不该跟着网络抖动。
                        netflow_on.store(fx.netflow_enabled, std::sync::atomic::Ordering::Relaxed);
                        if let Some(u) = fx.update {
                            maybe_self_update(&cfg2, &u, &mut up, &self_sha, &running, &mut last_update_fail);
                        }
                    }
                    Err(e) => {
                        fails += 1;
                        eprintln!("心跳失败（连续 {fails} 次）: {e}");
                        if is_unauthorized(&e) {
                            let mut st = hb_store.load();
                            forget_creds(&hb_store, &mut st);
                            std::process::exit(1); // systemd 拉起后重新 enroll
                        }
                        if fails >= update::ROLLBACK_AFTER_FAILS && up.has_pending() {
                            update::rollback(&mut up, &self_sha, &format!("连续 {fails} 次心跳失败"));
                        }
                    }
                }
                if cfg2.once {
                    return;
                }
                thread::sleep(Duration::from_secs(interval));
            }
        });
    }

    // 四元组采集线程（ADR 0010）。两层开关：
    //   本机刹车 OPS_HUB_NETFLOW=0 —— 这台机器强制不采（eBPF 出问题时的紧急禁用）；
    //   平台开关（core_netflow_config.enabled，心跳下发）—— 全局意图，页面/API 改。
    // 线程常驻、每轮先看开关：平台侧切换在「下一个采集窗口」生效，不用重启 agent。
    // 单进程后采集就在本进程内做（合并 runner 之前是经本地 socket 让 runner 跑）。
    // 只在 Linux 上启动：eBPF 仅 Linux 可用，其它平台起线程只会每 60s 报错。
    #[cfg(target_os = "linux")]
    if netflow_brake_off() {
        let client = client.clone();
        let netflow_on = netflow_on.clone();
        thread::spawn(move || {
            // BPF 常驻采集（ADR 0010 追记）：一次挂载、永不摘除，窗口只是聚合切面。
            // 旧实现 collect 60s + sleep 60s，一半时间没在监听，连接事件整窗丢失
            // （2026-12-31 真机 bpftool 采样定位的「少边」主因）。
            // 平台开关在 on_flows 里判 —— 关闭时 session 会 detach 返回，零内核开销，
            // 重新打开下一个窗口即生效，无需重启 agent。
            loop {
                match netflow::session(
                    netflow::WINDOW_SEC,
                    || netflow_on.load(std::sync::atomic::Ordering::Relaxed),
                    |flows, window_start_ms| {
                        if flows.is_empty() {
                            return;
                        }
                        if let Err(e) = post_netflows(&client, &flows, window_start_ms) {
                            eprintln!("上报四元组失败（{} 条已丢弃）: {e}", flows.len());
                        }
                    },
                ) {
                    // 返回 Ok = 平台开关关闭（detach）；Err = 挂载失败（无 CAP_BPF 等）。
                    // 两种情况都歇一个窗口再重试，与旧版逐窗报错的可观测性一致。
                    Ok(()) | Err(_) => thread::sleep(Duration::from_secs(netflow::WINDOW_SEC)),
                }
            }
        });
    }

    // 主线程做长轮询
    loop {
        let started = Instant::now();
        match poll(&client) {
            Ok(tasks) => {
                // 服务端本该把请求按住 25 秒。如果它秒回空（代理提前返回、
                // 参数被忽略、或者服务端有 bug），不要变成忙等 —— 一台机器
                // 就能把平台打满。这里给一个下限。
                if tasks.is_empty() && started.elapsed() < Duration::from_secs(1) {
                    thread::sleep(Duration::from_secs(1));
                }
                for t in tasks {
                    // 幂等 L3：已经完成过的任务不重复执行，直接把结果重放回去
                    if let Some(done) = store.load().done(&t.id).cloned() {
                        eprintln!("任务 {} 已执行过（退出码 {}），重放结果", t.id, done.exit_code);
                        let _ = finish(&client, &t.id, done.exit_code, "重放：本地已有执行记录");
                        continue;
                    }
                    running.lock().unwrap().insert(t.id.clone());
                    eprintln!("开始执行任务 {} 《{}》", t.id, t.title);
                    let client = client.clone();
                    let store = store.clone();
                    let running = running.clone();
                    let cancels = cancels.clone();
                    let state_ = store.clone();
                    thread::spawn(move || {
                        let (code, err) = exec(&client, &t, &cancels);
                        let mut s: State = state_.load();
                        s.remember(&t.id, code, now_unix());
                        // 先落盘再上报：顺序反了会让「平台以为失败、本地其实跑了」变成重复执行
                        if let Err(e) = state_.save(&s) {
                            eprintln!("保存执行记录失败: {e}");
                        }
                        if let Err(e) = finish(&client, &t.id, code, &err) {
                            eprintln!("上报结果失败（下次重派会靠幂等记录兜住）: {e}");
                        }
                        running.lock().unwrap().remove(&t.id);
                    });
                }
                if cfg.once {
                    return;
                }
            }
            Err(e) => {
                eprintln!("取任务失败: {e}");
                if is_unauthorized(&e) {
                    let mut st = store.load();
                    forget_creds(&store, &mut st);
                    std::process::exit(1); // systemd 拉起后重新 enroll
                }
                if cfg.once {
                    return;
                }
                thread::sleep(Duration::from_secs(5));
            }
        }
    }
}

// capabilities 单进程后恒为本二进制编译进去的模块 —— 没有 runner 可不可达的问题，
// 也不存在「只升了 agent 没装 runner」的错位。
fn capabilities() -> Vec<String> {
    modules::capabilities()
}

// isUnauthorized 判断是不是「凭据不被认可」。
//
// 这种情况必须自愈：本地 state.json 里的 agent_id/secret 和库里的对不上（换过库、
// 换过加入令牌、重装时沿用旧状态、从别的机器拷过目录），后续每个请求都会 401，
// 而 agent 会一直重试 —— 现象就是「重装完还是离线」，且日志里只有一行 401。
// 处理办法是丢掉凭据退出，让 systemd 拉起后重新 enroll（加入令牌还在环境变量里）。
fn is_unauthorized(e: &str) -> bool {
    // 401 = 凭据不被认可；409 = agent_id 在库里不存在（心跳命中 0 行）。
    // 两者都只能靠「重新登记」恢复，继续重试没有意义。
    e.contains("HTTP 401") || e.contains("HTTP 409")
}

// forget_creds 清掉本地凭据，保留 recent_done（已完成任务记录还要用来防重复执行）。
fn forget_creds(store: &Store, st: &mut State) {
    if st.agent_id.is_empty() && st.secret.is_empty() {
        return;
    }
    eprintln!("本地凭据不被服务端认可，清除后重新登记");
    st.agent_id.clear();
    st.secret.clear();
    if let Err(e) = store.save(st) {
        eprintln!("清除凭据失败: {e}");
    }
}

fn short(sha: &str) -> &str {
    let n = sha.len().min(7);
    &sha[..n]
}

// maybe_self_update 换掉自己的二进制并退出，让 systemd 用新版本拉起。
//
// 单进程后这是**全量生效**的更新：心跳、执行器、eBPF 采集都随重启换新，
// 不再存在「runner 跑着旧版本」的错位（合并前正是靠 socket 通知 runner 重启
// 来补救，该机制已随合并删除）。
//
// 三条不做升级的情况，每条都有具体原因：
//   1. sha 和当前一致 —— 已经是最新
//   2. 这个版本之前被判定坏过（blocked）—— 否则「更新→失败→回滚→再更新」死循环
//   3. **有作业正在跑** —— 升级会重启 agent，正在执行的任务在平台侧会变成
//      「结果未知」，那不是升级该做的事。等它跑完。
fn maybe_self_update(
    cfg: &Config,
    upd: &Value,
    st: &mut update::State,
    self_sha: &str,
    running: &Arc<Mutex<BTreeSet<String>>>,
    last_fail: &mut Option<(String, Instant)>,
) {
    if !upd["enabled"].as_bool().unwrap_or(false) {
        return;
    }
    let want = upd["sha256"].as_str().unwrap_or("").trim();
    if want.is_empty() || want == self_sha || st.is_blocked(want) {
        return;
    }
    if !running.lock().unwrap().is_empty() {
        return;
    }
    // 同一个版本下载失败后 10 分钟内不重试：一个十几 MB 的二进制每 30 秒重下一次，
    // 上百台机器同时下就是自己把带宽打满。等一个版本号变了自然重来。
    if let Some((sha, t)) = last_fail.as_ref() {
        if sha == want && t.elapsed() < Duration::from_secs(600) {
            return;
        }
    }

    // 优先用「agent 自己配置的 server 地址」拼下载地址：
    // 内网机器装的时候用的是内网地址，拿服务端给的绝对 url 会走到公网域名上下不来。
    let url = match upd["file"].as_str() {
        Some(f) => format!("{}/agent/{}", cfg.server.trim_end_matches('/'), f),
        None => upd["url"].as_str().unwrap_or("").to_string(),
    };
    if url.is_empty() {
        return;
    }

    eprintln!(
        "发现新版本 {}（当前 {}），准备更新：{}",
        short(want),
        short(self_sha),
        url
    );
    // 错开各机器的更新时刻，避免同一秒全平台重启
    thread::sleep(Duration::from_secs(update::stagger_delay()));
    match update::apply(&url, want) {
        Ok(()) => {
            st.mark_pending(want);
            eprintln!("更新完成，退出让 systemd 拉起新版本");
            std::process::exit(0);
        }
        Err(e) => {
            *last_fail = Some((want.to_string(), Instant::now()));
            eprintln!("更新失败，保持当前版本（10 分钟内不再重试）: {e}");
        }
    }
}

fn enroll(cfg: &Config, store: &Store, st: &mut State) -> Result<(), String> {
    if cfg.token.is_empty() {
        return Err("本地没有凭据，且没有提供 --token，无法登记".into());
    }
    let mut info = hostinfo::collect(&cfg.server);
    info.capabilities = capabilities();
    let body = serde_json::to_string(&info).map_err(|e| e.to_string())?;
    let raw = http::enroll(&cfg.server, &cfg.token, &body, Duration::from_secs(20))?;
    let v: Value = serde_json::from_str(&raw).map_err(|e| format!("响应不是 JSON: {e}"))?;

    st.agent_id = v["agent_id"].as_str().unwrap_or_default().to_string();
    st.secret = v["secret"].as_str().unwrap_or_default().to_string();
    if st.agent_id.is_empty() || st.secret.is_empty() {
        return Err("服务端没有返回 agent_id / secret".into());
    }
    store.save(st)?;
    eprintln!("登记成功：agent_id={}", st.agent_id);
    Ok(())
}

/// 心跳带回来的额外动作：自更新信息 + 采集开关。
struct HeartbeatFx {
    update: Option<Value>,
    netflow_enabled: bool,
}

fn heartbeat(
    client: &Client,
    running: &Arc<Mutex<BTreeSet<String>>>,
    cancels: &Arc<Mutex<BTreeSet<String>>>,
) -> Result<HeartbeatFx, String> {
    let ids: Vec<String> = running.lock().unwrap().iter().cloned().collect();
    let body = json!({
        "mem_used_bytes": hostinfo::mem_used(),
        "agent_version": crate::VERSION,
        "capabilities": capabilities(),
        "max_parallel": 1,
        "running_tasks": ids,
    })
    .to_string();

    let raw = client.post(
        "/api/v1/agent/heartbeat",
        "",
        &body,
        Duration::from_secs(15),
    )?;
    let v: Value = serde_json::from_str(&raw).map_err(|e| format!("响应不是 JSON: {e}"))?;
    if let Some(list) = v["cancel"].as_array() {
        let mut c = cancels.lock().unwrap();
        for id in list {
            if let Some(s) = id.as_str() {
                c.insert(s.to_string());
            }
        }
    }
    // 自更新信息顺路带回来，不用另开一条通道
    Ok(HeartbeatFx {
        update: if v["update"].is_object() {
            Some(v["update"].clone())
        } else {
            None
        },
        // 老服务端没有这个字段 → false（fail-closed：拿不到明确指令就不采）
        netflow_enabled: v["netflow"]["enabled"].as_bool().unwrap_or(false),
    })
}

fn poll(client: &Client) -> Result<Vec<Task>, String> {
    let raw = client.post(
        "/api/v1/agent/poll",
        "wait=25",
        "{}",
        Duration::from_secs(40),
    )?;
    let v: Value = serde_json::from_str(&raw).map_err(|e| format!("响应不是 JSON: {e}"))?;
    let tasks = v["tasks"]
        .as_array()
        .cloned()
        .unwrap_or_default()
        .into_iter()
        .filter_map(|t| serde_json::from_value::<Task>(t).ok())
        .collect();
    Ok(tasks)
}

/// 执行一个任务：进程内跑模块（合并 runner），日志批量上报。返回退出码。
///
/// 取消语义（合并后的取舍）：之前靠「agent 断开 socket → runner 停止输出」，
/// 那本来就是弱取消 —— runner 里的 shell 进程组其实会继续跑完。合并后没有
/// 断开连接这个动作，取消 = 记录标记 + 结果标注，作业照常跑到自身 timeout
/// 收尾。真要强杀是另一个量级的机制（进程组管理），等有真实需求再说。
fn exec(
    client: &Client,
    t: &Task,
    cancels: &Arc<Mutex<BTreeSet<String>>>,
) -> (i32, String) {
    let params: std::collections::BTreeMap<String, String> = t
        .params
        .as_object()
        .map(|m| {
            m.iter()
                .map(|(k, v)| {
                    let s = match v {
                        Value::String(s) => s.clone(),
                        other => other.to_string(),
                    };
                    (k.clone(), s)
                })
                .collect()
        })
        .unwrap_or_default();

    let timeout = Duration::from_secs(t.timeout_sec.clamp(1, 24 * 3600));
    let (tx, rx) = mpsc::channel::<(&'static str, String)>();

    // 原样转发 spec：dry_run 已经在里面（服务端写进快照），agent 不自己判断
    let spec = t.spec.clone();
    let task_params = params;
    thread::spawn(move || {
        let mut sink = |stream: &str, line: &str| {
            // 只放行已知 stream；未知值归入 out
            let s: &'static str = match stream {
                "err" => "err",
                "info" => "info",
                "ok" => "ok",
                _ => "out",
            };
            let _ = tx.send((s, line.to_string()));
        };
        let code = match modules::run(&spec, &task_params, false, timeout, &mut sink) {
            Ok(c) => c,
            Err(e) => {
                let _ = tx.send(("err", e));
                2
            }
        };
        let _ = tx.send(("__exit__", code.to_string()));
    });

    let mut batch: Vec<Value> = Vec::new();
    let mut seq = 0u64;
    let mut last_flush = Instant::now();
    let mut cancelled = false;
    let started = Instant::now();

    let code: i32 = loop {
        // 外层超时兜底：模块内部各有自己的 deadline（shell=timeout、netflow=窗口），
        // 这是防「模块线程卡死」的最后一道闸。
        let left = timeout.saturating_sub(started.elapsed()) + Duration::from_secs(10);
        match rx.recv_timeout(left) {
            Ok((stream, line)) => {
                if stream == "__exit__" {
                    break line.parse().unwrap_or(1);
                }
                seq += 1;
                batch.push(json!({
                    "seq": seq,
                    "stream": stream,
                    "line": line,
                }));
            }
            Err(mpsc::RecvTimeoutError::Timeout) => {
                break 124; // 与 coreutils timeout 一致
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                break 1;
            }
        }

        // 平台请求取消：合并后无法即时中止模块线程，标记后照常收尾，
        // 结果以 130 上报（平台看到「已中止」文案）。
        if cancels.lock().unwrap().remove(&t.id) {
            cancelled = true;
        }

        if batch.len() >= 20 || last_flush.elapsed() > Duration::from_millis(200) {
            flush_logs(client, &t.id, &mut batch);
            last_flush = Instant::now();
        }
    };

    // 模块线程可能还卡着（超时路径）——再收一轮已经产出的日志。
    while let Ok((stream, line)) = rx.try_recv() {
        if stream == "__exit__" {
            break;
        }
        seq += 1;
        batch.push(json!({
            "seq": seq,
            "stream": stream,
            "line": line,
        }));
    }

    flush_logs(client, &t.id, &mut batch);
    if cancelled {
        return (130, "已中止（平台请求取消；单进程形态下作业跑到自身超时收尾）".to_string());
    }
    let err = if code == 0 {
        String::new()
    } else {
        format!("作业返回退出码 {code}")
    };
    (code, err)
}

fn flush_logs(client: &Client, task_id: &str, batch: &mut Vec<Value>) {
    if batch.is_empty() {
        return;
    }
    let body = json!({ "lines": batch }).to_string();
    let path = format!("/api/v1/agent/tasks/{task_id}/log");
    if let Err(e) = client.post(&path, "", &body, Duration::from_secs(15)) {
        // 日志丢了不影响作业结果，别让它拖垮执行
        eprintln!("上报日志失败（{} 行已丢弃）: {e}", batch.len());
    }
    batch.clear();
}

// finish 上报结果。
//
// 不带时间戳：完成时间由服务端盖 now()。被管机器的时钟经常是错的，让它决定
// 「什么时候完成的」没有意义 —— 而且这里曾经因为发数字、服务端按字符串解析，
// 导致每个 finish 都 400，任务永远卡在 leased。
//
// 失败重试 3 次：这一次上报失败，任务就要等 reaper 打回队列再重放（两分钟起步），
// 而期间用户看到的是「一直运行中」。多试两次的代价远小于此。
fn finish(client: &Client, task_id: &str, exit_code: i32, err: &str) -> Result<(), String> {
    let body = json!({ "exit_code": exit_code, "error": err }).to_string();
    let path = format!("/api/v1/agent/tasks/{task_id}/finish");
    let mut last = String::new();
    for i in 0..3 {
        match client.post(&path, "", &body, Duration::from_secs(20)) {
            Ok(_) => return Ok(()),
            Err(e) => {
                last = e;
                if i < 2 {
                    thread::sleep(Duration::from_millis(800));
                }
            }
        }
    }
    Err(last)
}

fn now_unix() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

// netflow_brake_off 本机有没有踩刹车：OPS_HUB_NETFLOW=0 强制禁用这台机器的采集。
// 未设置或任何其他值 = 跟平台的全局开关走（core_netflow_config，心跳下发）。
// 「开」的意图在平台统一管理；env 只留一个不碰平台就能拉下的紧急刹车。
fn netflow_brake_off() -> bool {
    std::env::var("OPS_HUB_NETFLOW").unwrap_or_default().trim() != "0"
}

// post_netflows 把一批边发到平台。重试 2 次 —— 一次丢一个窗口，
// 下一个 60s 就补不回来（那些四元组只在当时有流量）。
// hhmmss unix 毫秒 → UTC HH:MM:SS（节点 journal 就是 UTC 时间戳，方便对齐）。
fn hhmmss(unix_ms: u64) -> String {
    let s = (unix_ms / 1000) % 86400;
    format!("{:02}:{:02}:{:02}", s / 3600, (s % 3600) / 60, s % 60)
}

// saved_of 从平台上报回执里取 saved 计数（{"ok":true,"saved":N}）。
// 手工提取而不是引 serde_json：这里只读一个数字，契约测试锁了响应格式。
fn saved_of(body: &str) -> u64 {
    match body.split("\"saved\":").nth(1) {
        Some(rest) => rest
            .trim_start()
            .chars()
            .take_while(|c| c.is_ascii_digit())
            .collect::<String>()
            .parse()
            .unwrap_or(0),
        None => 0,
    }
}

fn post_netflows(
    client: &Client,
    flows: &[netflow::Flow],
    window_start_ms: u64,
) -> Result<(), String> {
    // 按连接数降序：万一哪一层截断，丢的是 count 最小的长尾（一次性连接），
    // 不是随机子集；顺带让请求内容确定 —— 旧版是哈希序，同样的数据每次顺序都不同。
    let mut sorted: Vec<&netflow::Flow> = flows.iter().collect();
    sorted.sort_by(|a, b| b.count.cmp(&a.count));

    // 平台侧单次上限（netflowMaxFlows）只是防滥用护栏：这里按片上报，
    // 正常数据一条不少，只有单片请求才会触到上限。
    let chunks = sorted.chunks(netflow::MAX_FLOWS_PER_POST).collect::<Vec<_>>();
    let mut saved_total = 0u64;
    for (idx, chunk) in chunks.iter().enumerate() {
        // flow_to_json 逐条序列化后手工拼数组：键序稳定、无中间 Value 分配，
        // 与平台侧的契约测试（netflow_api_test.go）锁同一份格式。
        let items: Vec<String> = chunk.iter().map(|f| netflow::flow_to_json(f)).collect();
        let body = format!(
            "{{\"window_sec\":{},\"window_start_ms\":{},\"flows\":[{}]}}",
            netflow::WINDOW_SEC,
            window_start_ms,
            items.join(",")
        );
        let mut last = String::new();
        let mut resp_body = String::new();
        let mut ok = false;
        for i in 0..2 {
            match client.post(
                "/api/v1/agent/netflows",
                "",
                &body,
                Duration::from_secs(20),
            ) {
                Ok(resp) => {
                    resp_body = resp;
                    ok = true;
                    break;
                }
                Err(e) => {
                    last = e;
                    if i == 0 {
                        thread::sleep(Duration::from_millis(500));
                    }
                }
            }
        }
        if !ok {
            return Err(format!("{} 条的分片上报失败: {}", chunk.len(), last));
        }
        saved_total += saved_of(&resp_body);
        // 回执日志：每个窗口一条，journal 里可逐窗核对「发了多少、平台收了多少」
        // —— 这是「采集是否完整」的第一现场（ADR 0010 追记）。win= 窗口起始
        // （UTC），和 conntrack 采样时间对得上。
        eprintln!(
            "四元组上报 win={} edges={} saved={} 分片 {}/{}",
            hhmmss(window_start_ms),
            chunk.len(),
            saved_of(&resp_body),
            idx + 1,
            chunks.len()
        );
    }
    if chunks.len() > 1 {
        eprintln!("四元组上报完成 edges={} saved={}", flows.len(), saved_total);
    }
    Ok(())
}
