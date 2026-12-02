// agent 自更新。
//
// 为什么需要：agent 装在每台机器上，有 bug 或要加采集项时，总不能让运维逐台
// 重新跑安装脚本。让 agent 自己换掉自己。
//
// 关键技术点（都是踩过或想清楚才敢写的）：
//
// 1. Linux 允许覆盖**正在运行**的可执行文件。进程持有 inode，rename 之后
//    旧进程继续用旧 inode，新进程用新的。所以更新不需要停机，也不存在
//    "替换到一半文件被占用"。
//
// 2. 临时文件必须放在**同一目录**。跨文件系统 rename 会 EXDEV 失败，
//    而 /tmp 和 /usr/local/bin 经常不是同一个 fs。
//
// 3. 新版本可能起不来（协议不兼容、逻辑 bug）。必须能自动退回旧版本，
//    否则一次坏发布就让全部机器失联。回滚策略见 maybe_rollback()。
//
// 4. 回滚之后不能又被更新成同一个坏版本 —— 否则无限循环。用 blocked 记住它。

use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::fs;
use std::io::Read;
use std::path::PathBuf;
use std::process::exit;
use std::time::{SystemTime, UNIX_EPOCH};

// 本模块分成两半：
//   ① 回滚安全网（load / stale_pending / confirm / rollback）—— 已在跑，它才是
//      「换上去了但起不来」时不至于让机器失联的那部分。
//   ② 下载安装（apply / mark_pending / stagger_delay / is_blocked）—— 需要平台在
//      心跳响应里下发 {enabled, url, sha256} 才会被调用，服务端还没实现。
//      先留着（而不是删掉），因为它已经想清楚了自更新的几个坑（同目录 rename、
//      跨 fs EXDEV、坏版本 blocked 防死循环），删了下次要重新踩一遍。

/// 连续上报失败多少次才判定"新版本坏了"并回滚。
/// 60s 一次心跳，5 次约 5 分钟 —— 足够区分"网络抖动"和"真坏了"。
pub const ROLLBACK_AFTER_FAILS: u32 = 5;

/// 下载体积上限，防止被喂一个大文件打爆磁盘。
const MAX_DOWNLOAD: u64 = 64 * 1024 * 1024;

/// 新版本换上后最多给多久"证明自己活着"。
///
/// 这个兜底专门对付「新版本一启动就崩」：那种情况下进程根本没机会累加
/// 上报失败次数（计数器在内存里，每次 systemd 重启都归零），
/// 光靠 ROLLBACK_AFTER_FAILS 会无限重启、机器彻底失联。
/// 改成看 pending 的年龄，5 分钟还没确认就退回旧版。
const PENDING_TIMEOUT_SECS: i64 = 300;

#[derive(Debug, Default, Serialize, Deserialize)]
pub struct State {
    /// 刚换上的版本 sha，还没上报成功确认过。上报成功即清空。
    #[serde(default)]
    pending: Option<String>,
    /// pending 写入时刻（unix 秒）。用来判断「换上多久了还没确认」。
    #[serde(default)]
    since: Option<i64>,
    /// 回滚过的版本 sha，永不再试（防止"更新→失败→回滚→又更新"的死循环）。
    #[serde(default)]
    blocked: Option<String>,
    /// 累计尝试次数，只用于日志。
    #[serde(default)]
    attempts: u32,
}

fn state_path() -> PathBuf {
    // systemd 的 StateDirectory=ops-hub-agent 会建好这个目录并给足权限。
    //
    // 注意是 update.json 而不是 state.json：state.json 现在是下发通道的
    // 「凭据 + 已完成任务记录」，两个结构写同一个文件会互相覆盖 ——
    // 自更新把凭据冲掉，agent 就再也取不到任务了。
    PathBuf::from("/var/lib/ops-hub-agent/update.json")
}

impl State {
    pub fn load() -> State {
        fs::read_to_string(state_path())
            .ok()
            .and_then(|s| serde_json::from_str(&s).ok())
            .unwrap_or_default()
    }

    fn save(&self) {
        let p = state_path();
        if let Some(dir) = p.parent() {
            let _ = fs::create_dir_all(dir);
        }
        if let Ok(s) = serde_json::to_string(self) {
            let _ = fs::write(&p, s);
        }
    }

    pub fn is_blocked(&self, sha: &str) -> bool {
        self.blocked.as_deref() == Some(sha)
    }

    pub fn has_pending(&self) -> bool {
        self.pending.is_some()
    }

    /// 换上后超时未确认 → 返回该版本的 sha，调用方应回滚。
    ///
    /// 覆盖「新版本启动即崩」：此时上报失败计数器永远是 0，
    /// 只有时间能证明它起不来。
    pub fn stale_pending(&self) -> Option<String> {
        let sha = self.pending.clone()?;
        let since = self.since?;
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs() as i64)
            .unwrap_or(0);
        if now.saturating_sub(since) > PENDING_TIMEOUT_SECS {
            Some(sha)
        } else {
            None
        }
    }

    /// 上报成功 = 新版本活着 = 确认。清掉 pending。
    pub fn confirm(&mut self) {
        if self.pending.take().is_some() {
            self.since = None;
            self.save();
        }
    }

    /// pending 记的不是当前跑的版本（有人手动换过二进制），清掉。
    pub fn drop_stale_pending(&mut self, my_sha: &str) {
        if let Some(p) = &self.pending {
            if p != my_sha {
                self.pending = None;
                self.since = None;
                self.save();
            }
        }
    }

    pub fn mark_pending(&mut self, sha: &str) {
        self.pending = Some(sha.to_string());
        self.since = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs() as i64)
            .ok();
        self.attempts += 1;
        self.save();
    }

    fn block(&mut self, sha: &str) {
        self.blocked = Some(sha.to_string());
        self.pending = None;
        self.since = None;
        self.save();
    }
}

/// 当前运行的二进制路径。走 /proc/self/exe 而不是写死路径，
/// 这样装在别处（或手工指定）也能正确自更新。
pub fn self_path() -> PathBuf {
    fs::read_link("/proc/self/exe").unwrap_or_else(|_| PathBuf::from("/usr/local/bin/ops-hub-agent"))
}

/// 算文件 sha256（小写 hex）。
pub fn sha256_of(path: &PathBuf) -> Option<String> {
    let mut f = fs::File::open(path).ok()?;
    let mut buf = Vec::new();
    f.read_to_end(&mut buf).ok()?;
    if buf.is_empty() {
        return None;
    }
    let mut h = Sha256::new();
    h.update(&buf);
    Some(format!("{:x}", h.finalize()))
}

/// 下载、校验、替换。
///
/// 替换是三步：写临时文件 → 备份当前为 .prev → rename 覆盖。
/// rename 在同一文件系统内是原子的，所以不存在"新版半截文件正在被 exec"。
pub fn apply(url: &str, expect_sha: &str) -> Result<(), String> {
    let cur = self_path();

    let resp = ureq::get(url)
        .timeout(std::time::Duration::from_secs(60))
        .call()
        .map_err(|e| format!("下载失败: {e}"))?;

    let mut buf = Vec::new();
    resp.into_reader()
        .take(MAX_DOWNLOAD)
        .read_to_end(&mut buf)
        .map_err(|e| format!("读取失败: {e}"))?;

    // 校验：防止拿到半截文件、HTML 错误页、或者被中间人替换
    let mut h = Sha256::new();
    h.update(&buf);
    let got = format!("{:x}", h.finalize());
    if got != expect_sha {
        return Err(format!("sha256 不匹配（服务端 {expect_sha}，实际 {got}）"));
    }

    // 临时文件放同目录，保证 rename 不跨文件系统
    let tmp = cur.with_file_name(".ops-hub-agent.new");
    fs::write(&tmp, &buf).map_err(|e| format!("写临时文件失败（权限？）: {e}"))?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&tmp, fs::Permissions::from_mode(0o755));
    }

    // 备份当前版本，供回滚
    let prev = PathBuf::from(format!("{}.prev", cur.display()));
    fs::copy(&cur, &prev).map_err(|e| format!("备份旧版本失败: {e}"))?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&prev, fs::Permissions::from_mode(0o755));
    }

    fs::rename(&tmp, &cur).map_err(|e| format!("替换失败: {e}"))?;
    Ok(())
}

/// 回滚到 .prev，并把坏版本记进 blocked。
///
/// 返回后调用方应 exit(0) —— 让 systemd 用旧版本重新拉起。
pub fn rollback(st: &mut State, bad_sha: &str, reason: &str) {
    let cur = self_path();
    let prev = PathBuf::from(format!("{}.prev", cur.display()));

    eprintln!("检测到新版本不可用（{reason}），回滚到上一版本");

    if !prev.exists() {
        eprintln!("无法回滚：找不到 {}", prev.display());
        // 记下坏的，至少别再来一次
        st.block(bad_sha);
        exit(1);
    }

    // 坏版本改名留档，方便事后排查（也避免 rename 时目标已存在）
    let bad = PathBuf::from(format!("{}.bad", cur.display()));
    let _ = fs::remove_file(&bad);
    let _ = fs::rename(&cur, &bad);

    match fs::rename(&prev, &cur) {
        Ok(()) => {
            st.block(bad_sha);
            eprintln!("已回滚；坏版本留在 {} 供排查", bad.display());
            exit(0); // systemd Restart=always 会用旧版本重新拉起
        }
        Err(e) => {
            eprintln!("回滚失败: {e}");
            st.block(bad_sha);
            exit(1);
        }
    }
}

/// 每台机器错开更新时间的秒数（0~50）。
///
/// 用系统时钟的纳秒取模：同一份二进制在各机器上的值天然不同，
/// 不需要额外随机源。上限压在上报间隔（60s）以内，避免更新期间被判离线。
pub fn stagger_delay() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.subsec_nanos() as u64 % 50)
        .unwrap_or(0)
}
