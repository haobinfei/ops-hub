//! 带签名的 HTTP 客户端。
//!
//! 每个请求都带 `Authorization: Agent id=.., ts=.., nonce=.., sig=..`，
//! 签名把「方法 + 路径 + 时间 + 一次性随机数 + 请求体哈希」绑在一起。
//! 这样即使某一层代理把明文头留档，抓到的头也不能拿去改路径或改体重放。

use std::fs::File;
use std::io::Read;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use crate::hmac;

pub struct Client {
    base: String,
    id: String,
    key: Vec<u8>,
}

impl Client {
    pub fn new(base: &str, id: &str, secret_hex: &str) -> Result<Client, String> {
        let key = hmac::from_hex(secret_hex).ok_or("服务端下发的 secret 不是合法 hex")?;
        Ok(Client {
            base: base.trim_end_matches('/').to_string(),
            id: id.to_string(),
            key,
        })
    }

    /// POST 一个 JSON。path 不含 query（签名只覆盖 path，服务端同理）。
    pub fn post(
        &self,
        path: &str,
        query: &str,
        body: &str,
        timeout: Duration,
    ) -> Result<String, String> {
        let ts = now_unix();
        let nonce = random_hex(8)?;
        let canonical = format!(
            "POST\n{}\n{}\n{}\n{}",
            path,
            ts,
            nonce,
            hmac::sha256_hex(body.as_bytes())
        );
        let sig = hmac::to_hex(&hmac::hmac_sha256(&self.key, canonical.as_bytes()));
        let auth = format!("Agent id={}, ts={}, nonce={}, sig={}", self.id, ts, nonce, sig);

        let url = if query.is_empty() {
            format!("{}{}", self.base, path)
        } else {
            format!("{}{}?{}", self.base, path, query)
        };

        let resp = ureq::post(&url)
            .set("Content-Type", "application/json")
            .set("Authorization", &auth)
            .timeout(timeout)
            .send_string(body);

        read_resp(resp)
    }
}

/// enroll 用加入令牌，不走签名（此时还没有 agent_id）。
pub fn enroll(server: &str, token: &str, body: &str, timeout: Duration) -> Result<String, String> {
    let url = format!("{}/api/v1/agent/enroll", server.trim_end_matches('/'));
    let resp = ureq::post(&url)
        .set("Content-Type", "application/json")
        .set("X-Agent-Token", token)
        .timeout(timeout)
        .send_string(body);
    read_resp(resp)
}

fn read_resp(resp: Result<ureq::Response, ureq::Error>) -> Result<String, String> {
    match resp {
        Ok(r) => r.into_string().map_err(|e| format!("读取响应失败: {e}")),
        Err(ureq::Error::Status(code, r)) => {
            let body = r.into_string().unwrap_or_default();
            Err(format!("HTTP {code}: {}", body.trim()))
        }
        Err(e) => Err(format!("请求失败: {e}")),
    }
}

fn now_unix() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

/// 从 /dev/urandom 取随机字节。不引 rand crate —— 这里只需要「不可预测且不重复」。
pub fn random_hex(n: usize) -> Result<String, String> {
    let mut buf = vec![0u8; n];
    File::open("/dev/urandom")
        .and_then(|mut f| f.read_exact(&mut buf))
        .map_err(|e| format!("读取 /dev/urandom 失败: {e}"))?;
    Ok(hmac::to_hex(&buf))
}

#[cfg(test)]
mod tests {
    use crate::hmac;

    // 跨语言契约：服务端 internal/core/agent_sign_test.go 有同一个向量。
    // 两边算出不同值 = 所有 agent 请求都会 401，而且日志只会说「签名不正确」。
    #[test]
    fn signature_matches_go_vector() {
        let key = hmac::from_hex(
            "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
        )
        .unwrap();
        let body = r#"{"a":1}"#;
        let canonical = format!(
            "POST\n{}\n{}\n{}\n{}",
            "/api/v1/agent/poll",
            "1700000000",
            "abcd1234",
            hmac::sha256_hex(body.as_bytes())
        );
        let sig = hmac::to_hex(&hmac::hmac_sha256(&key, canonical.as_bytes()));
        assert_eq!(
            sig,
            "2554b34a5acc79c7837eb263b901fb99238bf142a6709c291d75a8c1b48bb2d1"
        );
    }
}
