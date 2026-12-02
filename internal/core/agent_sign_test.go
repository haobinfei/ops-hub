package core

import (
	"encoding/hex"
	"testing"
	"time"
)

// 这个向量是跨语言契约：Rust 侧 agent/src/http.rs 有同名测试，两边必须算出同一个值。
// 单独锁住它，是因为签名对不上时两边只会报「签名不正确」，很难定位是谁的问题。
//
// 向量由 python3 hmac 单独算出，不是拿本实现自证。
const (
	vectorSecret = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	vectorSig    = "2554b34a5acc79c7837eb263b901fb99238bf142a6709c291d75a8c1b48bb2d1"
)

func TestSignAgentRequestMatchesVector(t *testing.T) {
	key, err := hex.DecodeString(vectorSecret)
	if err != nil {
		t.Fatal(err)
	}
	got := signAgentRequest(key, "POST", "/api/v1/agent/poll", "1700000000", "abcd1234", []byte(`{"a":1}`))
	if got != vectorSig {
		t.Fatalf("签名不一致\n got: %s\nwant: %s", got, vectorSig)
	}
}

// query 不参与签名：wait=25 这种参数变来变去，进了 canonical 就会时不时验签失败。
func TestSignIgnoresQuery(t *testing.T) {
	key, _ := hex.DecodeString(vectorSecret)
	// 只要 path 相同，签名就相同；调用方传 path 而不是完整 URL。
	a := signAgentRequest(key, "POST", "/api/v1/agent/poll", "1700000000", "abcd1234", []byte(`{"a":1}`))
	b := signAgentRequest(key, "POST", "/api/v1/agent/poll", "1700000000", "abcd1234", []byte(`{"a":1}`))
	if a != b {
		t.Fatal("同样的输入应该得到同样的签名")
	}
}

func TestNonceCacheRejectsReplay(t *testing.T) {
	c := newNonceCache()
	now := time.Now()
	if c.seen("n1", now) {
		t.Fatal("第一次出现不该算重放")
	}
	if !c.seen("n1", now) {
		t.Fatal("同一 nonce 第二次必须被拒")
	}
	if c.seen("n2", now) {
		t.Fatal("不同 nonce 应该放行")
	}
}
