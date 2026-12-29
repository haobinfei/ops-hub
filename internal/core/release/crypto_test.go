package release

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"testing"
)

func testKey(t *testing.T) string {
	t.Helper()
	var b [MasterKeySize]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return base64.StdEncoding.EncodeToString(b[:])
}

func TestParseMasterKey(t *testing.T) {
	b64 := testKey(t)
	mk, err := ParseMasterKey(b64, 3)
	if err != nil {
		t.Fatalf("合法主密钥应能解析：%v", err)
	}
	if mk.Version != 3 {
		t.Fatalf("version 应记下：%d", mk.Version)
	}
	if mk2, err := ParseMasterKey(b64, 0); err != nil || mk2.Version != 1 {
		t.Fatalf("version<=0 应默认 1：%v %v", mk2, err)
	}
	if _, err := ParseMasterKey("", 1); !errors.Is(err, ErrMasterKeyMissing) {
		t.Fatalf("空主密钥应返回 ErrMasterKeyMissing：%v", err)
	}
	if _, err := ParseMasterKey("not-base64!!", 1); !errors.Is(err, ErrMasterKeyInvalid) {
		t.Fatalf("坏 base64 应返回 ErrMasterKeyInvalid：%v", err)
	}
	short := base64.StdEncoding.EncodeToString([]byte("short"))
	if _, err := ParseMasterKey(short, 1); !errors.Is(err, ErrMasterKeyInvalid) {
		t.Fatalf("非 32 字节应报格式错：%v", err)
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	mk, err := ParseMasterKey(testKey(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----")
	ct, nonce, err := SealCredential(mk, "serving", plain)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if len(nonce) != nonceSize {
		t.Fatalf("nonce 应 12 字节：%d", len(nonce))
	}
	if bytes.Contains(ct, []byte("OPENSSH")) {
		t.Fatal("密文里不应出现明文片段")
	}
	got, err := OpenCredential(mk, "serving", ct, nonce)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("解开的内容应与明文一致")
	}
}

func TestOpenBindsAppID(t *testing.T) {
	mk, _ := ParseMasterKey(testKey(t), 1)
	ct, nonce, err := SealCredential(mk, "serving", []byte("token-for-serving"))
	if err != nil {
		t.Fatal(err)
	}
	// AAD = app_id：把 serving 的密文塞给 zhulong 必须解不开
	if _, err := OpenCredential(mk, "zhulong", ct, nonce); !errors.Is(err, ErrCredentialUndecryptable) {
		t.Fatalf("改了 app_id 应解不开：%v", err)
	}
}

func TestOpenWrongKeyOrTampered(t *testing.T) {
	mk1, _ := ParseMasterKey(testKey(t), 1)
	mk2, _ := ParseMasterKey(testKey(t), 2)
	ct, nonce, err := SealCredential(mk1, "serving", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCredential(mk2, "serving", ct, nonce); !errors.Is(err, ErrCredentialUndecryptable) {
		t.Fatalf("换主密钥应解不开：%v", err)
	}
	bad := append([]byte{}, ct...)
	bad[0] ^= 0xff
	if _, err := OpenCredential(mk1, "serving", bad, nonce); !errors.Is(err, ErrCredentialUndecryptable) {
		t.Fatalf("篡改密文应解不开：%v", err)
	}
	if _, err := OpenCredential(mk1, "serving", ct, []byte("short")); !errors.Is(err, ErrCredentialUndecryptable) {
		t.Fatalf("nonce 长度不对应返回不可解密：%v", err)
	}
	if _, _, err := SealCredential(nil, "serving", []byte("x")); !errors.Is(err, ErrMasterKeyMissing) {
		t.Fatalf("nil 主密钥应返回 ErrMasterKeyMissing：%v", err)
	}
}

func TestSealUsesFreshNonce(t *testing.T) {
	mk, _ := ParseMasterKey(testKey(t), 1)
	_, n1, _ := SealCredential(mk, "a", []byte("same"))
	_, n2, _ := SealCredential(mk, "a", []byte("same"))
	if bytes.Equal(n1, n2) {
		t.Fatal("两次加密的 nonce 不应相同（随机）")
	}
}
