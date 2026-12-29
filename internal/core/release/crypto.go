package release

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// 发布仓库凭据的加解密（ADR 0006）。
//
// 明文只出现在保存/连接仓库的请求里；落库的是 release_app_credentials 的 cipher+nonce；
// 主密钥（RELEASE_SECRET_KEY，32 字节 base64）只从 env 注入、**不进库、不进页面**。
// 算法 AES-256-GCM，nonce 12 字节随机，AAD = app_id（防把 A 的密文挪给 B 解）。

const (
	// MasterKeySize 主密钥原始字节数（AES-256）。
	MasterKeySize = 32
	// nonceSize GCM 标准 nonce 长度。
	nonceSize = 12
)

var (
	// ErrMasterKeyMissing 主密钥为空/未配置（调用方按 v0.10 降级处理：不阻断启动，只禁加密入库路径）。
	ErrMasterKeyMissing = errors.New("主密钥（RELEASE_SECRET_KEY）未配置")
	// ErrMasterKeyInvalid 主密钥不是 32 字节 base64。
	ErrMasterKeyInvalid = errors.New("主密钥格式不对：需 32 字节 base64（openssl rand -base64 32）")
	// ErrCredentialUndecryptable 密文解不开（换了主密钥 / 密文损坏 / app_id 不匹配）。
	ErrCredentialUndecryptable = errors.New("凭据不可解密，请重填")
)

// MasterKey 是解析后的主密钥 + 版本号（写进 release_app_credentials.key_version，供轮换）。
type MasterKey struct {
	key     [MasterKeySize]byte
	Version int
}

// ParseMasterKey 解析 base64 主密钥；空串返回 ErrMasterKeyMissing。
// 同时接受标准带 padding 与无 padding 的 base64（openssl rand -base64 32 是带 padding 的）。
func ParseMasterKey(b64 string, version int) (*MasterKey, error) {
	b64 = strings.TrimSpace(b64)
	if b64 == "" {
		return nil, ErrMasterKeyMissing
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		// 容忍无 padding
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(b64, "="))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrMasterKeyInvalid, err)
		}
	}
	if len(raw) != MasterKeySize {
		return nil, fmt.Errorf("%w（解出 %d 字节）", ErrMasterKeyInvalid, len(raw))
	}
	if version <= 0 {
		version = 1
	}
	mk := &MasterKey{Version: version}
	copy(mk.key[:], raw)
	return mk, nil
}

// SealCredential 用主密钥加密凭据明文（app_id 作 AAD）。返回密文与随机 nonce。
func SealCredential(mk *MasterKey, appID string, plaintext []byte) (cipherText, nonce []byte, err error) {
	if mk == nil {
		return nil, nil, ErrMasterKeyMissing
	}
	block, err := aes.NewCipher(mk.key[:])
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	cipherText = gcm.Seal(nil, nonce, plaintext, []byte(appID))
	return cipherText, nonce, nil
}

// OpenCredential 解密 release_app_credentials 的密文；解不开统一返回 ErrCredentialUndecryptable
// （不把底层 crypto 错误透给调用方/页面）。
func OpenCredential(mk *MasterKey, appID string, cipherText, nonce []byte) ([]byte, error) {
	if mk == nil {
		return nil, ErrMasterKeyMissing
	}
	if len(nonce) != nonceSize {
		return nil, ErrCredentialUndecryptable
	}
	block, err := aes.NewCipher(mk.key[:])
	if err != nil {
		return nil, ErrCredentialUndecryptable
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrCredentialUndecryptable
	}
	plain, err := gcm.Open(nil, nonce, cipherText, []byte(appID))
	if err != nil {
		return nil, ErrCredentialUndecryptable
	}
	return plain, nil
}
