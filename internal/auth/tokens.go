package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Signer 持有 RSA 私钥，负责签发与验签访问令牌。
// 密钥落在 JWT_KEY_DIR：丢了会导致已签发 token 全部失效，
// 但不需要重新配置任何客户端（除非轮换 kid），所以启动时只生成一次。
type Signer struct {
	priv *rsa.PrivateKey
	kid  string
	iss  string
}

type Claims struct {
	Email  string   `json:"email,omitempty"`
	Name   string   `json:"name,omitempty"`
	Groups []string `json:"groups,omitempty"`
	Scope  string   `json:"scope,omitempty"`
	Nonce  string   `json:"nonce,omitempty"`
	jwt.RegisteredClaims
}

func LoadOrCreateSigner(dir, issuer string) (*Signer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建密钥目录: %w", err)
	}
	path := filepath.Join(dir, "jwt_rsa.pem")
	priv, err := readKey(path)
	if errors.Is(err, os.ErrNotExist) {
		priv, err = rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, fmt.Errorf("生成 RSA 密钥: %w", err)
		}
		if err := writeKey(path, priv); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)

	return &Signer{priv: priv, kid: hex.EncodeToString(sum[:8]), iss: issuer}, nil
}

func readKey(path string) (*rsa.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("解析 PEM 失败: %s", path)
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("解析私钥: %w", err)
	}
	rsaKey, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("私钥不是 RSA: %s", path)
	}
	return rsaKey, nil
}

func writeKey(path string, k *rsa.PrivateKey) error {
	b := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	return os.WriteFile(path, b, 0o600)
}

func (s *Signer) Sign(u *User, clientID, scope string, ttl time.Duration) (string, error) {
	now := time.Now()
	claims := Claims{
		Email:  u.Email,
		Name:   u.Name,
		Groups: u.Groups,
		Scope:  scope,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.iss,
			Subject:   u.ID,
			Audience:  jwt.ClaimStrings{clientID},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-5 * time.Second)),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}
	t := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	t.Header["kid"] = s.kid
	return t.SignedString(s.priv)
}

// SignIDToken 签 OIDC 的 id_token：aud 是客户端，带 nonce，claims 与 userinfo 一致。
func (s *Signer) SignIDToken(u *User, clientID, nonce string, ttl time.Duration) (string, error) {
	now := time.Now()
	claims := Claims{
		Email:  u.Email,
		Name:   u.Name,
		Groups: u.Groups,
		Nonce:  nonce,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.iss,
			Subject:   u.ID,
			Audience:  jwt.ClaimStrings{clientID},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}
	t := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	t.Header["kid"] = s.kid
	return t.SignedString(s.priv)
}

func (s *Signer) Verify(raw string) (*Claims, error) {
	claims := &Claims{}
	tok, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("签名算法不支持: %v", t.Header["alg"])
		}
		return &s.priv.PublicKey, nil
	}, jwt.WithIssuer(s.iss), jwt.WithExpirationRequired())
	if err != nil {
		return nil, err
	}
	if !tok.Valid {
		return nil, errors.New("token 无效")
	}
	return claims, nil
}

// JWKS 返回公钥集合。只有一个 kid，但保持数组语义以便将来轮换。
func (s *Signer) JWKS() map[string]any {
	pub := &s.priv.PublicKey
	return map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": s.kid,
			"n":   b64(big.NewInt(0).SetBytes(pub.N.Bytes())),
			"e":   b64(big.NewInt(int64(pub.E))),
		}},
	}
}

func (s *Signer) Kid() string { return s.kid }

func b64(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.Bytes()) }
