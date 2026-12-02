//! agent 本地状态：凭据 + 已完成任务记录。
//!
//! `recent_done` 是防重复执行的最后一层（L3）。写入顺序很重要：
//! **先落盘 fsync，再上报 finish**。反过来的话「上报成功但本地没记」，
//! 平台一重派就会再执行一遍。

use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::fs::{self, File, OpenOptions};
use std::io::Write;
use std::path::{Path, PathBuf};

const KEEP_DONE: usize = 200;

#[derive(Serialize, Deserialize, Default, Clone)]
pub struct Done {
    pub exit_code: i32,
    pub at: u64,
}

#[derive(Serialize, Deserialize, Default, Clone)]
pub struct State {
    #[serde(default)]
    pub agent_id: String,
    #[serde(default)]
    pub secret: String,
    #[serde(default)]
    pub recent_done: BTreeMap<String, Done>,
}

pub struct Store {
    path: PathBuf,
}

impl Store {
    pub fn new(dir: &Path) -> Result<Store, String> {
        fs::create_dir_all(dir).map_err(|e| format!("创建状态目录 {} 失败: {e}", dir.display()))?;
        Ok(Store {
            path: dir.join("state.json"),
        })
    }

    pub fn load(&self) -> State {
        match fs::read_to_string(&self.path) {
            Ok(raw) => serde_json::from_str(&raw).unwrap_or_default(),
            Err(_) => State::default(),
        }
    }

    /// 原子写：临时文件 + fsync + rename + fsync 目录。
    ///
    /// 少了目录 fsync，断电后 rename 可能没落盘，机器上还留着旧文件 ——
    /// 而那正好是「已经执行过」这件事丢了。
    pub fn save(&self, st: &State) -> Result<(), String> {
        let tmp = self.path.with_extension("json.tmp");
        let raw = serde_json::to_vec_pretty(st).map_err(|e| e.to_string())?;

        {
            let mut f = File::create(&tmp).map_err(|e| format!("写 {} 失败: {e}", tmp.display()))?;
            f.write_all(&raw).map_err(|e| e.to_string())?;
            f.sync_all().map_err(|e| e.to_string())?;
        }
        fs::rename(&tmp, &self.path).map_err(|e| format!("替换 state.json 失败: {e}"))?;

        if let Some(parent) = self.path.parent() {
            if let Ok(d) = OpenOptions::new().read(true).open(parent) {
                let _ = d.sync_all();
            }
        }
        Ok(())
    }
}

impl State {
    pub fn remember(&mut self, task_id: &str, exit_code: i32, at: u64) {
        self.recent_done.insert(
            task_id.to_string(),
            Done {
                exit_code,
                at,
            },
        );
        if self.recent_done.len() > KEEP_DONE {
            let mut keys: Vec<String> = self.recent_done.keys().cloned().collect();
            keys.sort();
            for k in keys.into_iter().take(self.recent_done.len() - KEEP_DONE) {
                self.recent_done.remove(&k);
            }
        }
    }

    pub fn done(&self, task_id: &str) -> Option<&Done> {
        self.recent_done.get(task_id)
    }
}
