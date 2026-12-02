//! HMAC-SHA256。
//!
//! 不引 `hmac` crate：它只是为了复用 sha2，而 `sha2` 已经在依赖里（自更新校验用）。
//! 多一个 crate 就多一份审计面，而 HMAC 本身只有十几行。

use sha2::{Digest, Sha256};

const BLOCK: usize = 64;

pub fn hmac_sha256(key: &[u8], msg: &[u8]) -> [u8; 32] {
    let mut k = [0u8; BLOCK];
    if key.len() > BLOCK {
        let h = Sha256::digest(key);
        k[..h.len()].copy_from_slice(&h);
    } else {
        k[..key.len()].copy_from_slice(key);
    }

    let mut ipad = [0x36u8; BLOCK];
    let mut opad = [0x5cu8; BLOCK];
    for i in 0..BLOCK {
        ipad[i] ^= k[i];
        opad[i] ^= k[i];
    }

    let mut inner = Sha256::new();
    inner.update(ipad);
    inner.update(msg);
    let inner = inner.finalize();

    let mut outer = Sha256::new();
    outer.update(opad);
    outer.update(inner);
    let out = outer.finalize();

    let mut r = [0u8; 32];
    r.copy_from_slice(&out);
    r
}

pub fn to_hex(b: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut s = String::with_capacity(b.len() * 2);
    for v in b {
        s.push(HEX[(v >> 4) as usize] as char);
        s.push(HEX[(v & 0x0f) as usize] as char);
    }
    s
}

pub fn from_hex(s: &str) -> Option<Vec<u8>> {
    let s = s.trim();
    if s.len() % 2 != 0 {
        return None;
    }
    let mut out = Vec::with_capacity(s.len() / 2);
    let bytes = s.as_bytes();
    for i in (0..bytes.len()).step_by(2) {
        let hi = (bytes[i] as char).to_digit(16)?;
        let lo = (bytes[i + 1] as char).to_digit(16)?;
        out.push((hi * 16 + lo) as u8);
    }
    Some(out)
}

pub fn sha256_hex(b: &[u8]) -> String {
    to_hex(&Sha256::digest(b))
}

#[cfg(test)]
mod tests {
    use super::*;

    // RFC 4231 测试向量 2：key="Jefe", data="what do ya want for nothing?"
    #[test]
    fn rfc4231_case2() {
        let got = to_hex(&hmac_sha256(b"Jefe", b"what do ya want for nothing?"));
        assert_eq!(
            got,
            "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
        );
    }

    #[test]
    fn hex_roundtrip() {
        let v = vec![0u8, 1, 15, 16, 255];
        assert_eq!(from_hex(&to_hex(&v)).unwrap(), v);
    }
}
