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

// clientTokenClaims 是 client_credentials 用的声明。
//
// 故意不嵌 RegisteredClaims：那里的 Audience 是数组（ClaimStrings），
// 而阿里云 OIDC 联邦按**字符串**校验 aud，数组会直接被拒。这里手写字段，
// 保证 aud 序列化成 "xxx" 而不是 ["xxx"]。
type clientTokenClaims struct {
	Iss   string `json:"iss"`
	Sub   string `json:"sub"`
	Aud   string `json:"aud"`
	Iat   int64  `json:"iat"`
	Nbf   int64  `json:"nbf,omitempty"`
	Exp   int64  `json:"exp"`
	Scope string `json:"scope,omitempty"`
}

// 实现 jwt.Claims。序列化仍由结构体字段决定（aud 是字符串），
// 这些方法只是让 golang-jwt 能接受它作为 claims。
func (c clientTokenClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(c.Exp, 0)), nil
}
func (c clientTokenClaims) GetIssuedAt() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(c.Iat, 0)), nil
}
func (c clientTokenClaims) GetNotBefore() (*jwt.NumericDate, error) {
	if c.Nbf == 0 {
		return nil, nil
	}
	return jwt.NewNumericDate(time.Unix(c.Nbf, 0)), nil
}
func (c clientTokenClaims) GetIssuer() (string, error)  { return c.Iss, nil }
func (c clientTokenClaims) GetSubject() (string, error) { return c.Sub, nil }
func (c clientTokenClaims) GetAudience() (jwt.ClaimStrings, error) {
	return jwt.ClaimStrings{c.Aud}, nil
}

// SignClient 给「机器身份」签 token（client_credentials）。
//
// sub 用 client_id：云厂商的信任策略钉的就是它，必须稳定、可预测。
// 不带 email / name / groups —— 这不是某个人的身份，混进用户字段只会让
// 下游误以为它是可代表人的 token。
func (s *Signer) SignClient(clientID, aud, scope string, ttl time.Duration) (string, error) {
	now := time.Now()
	claims := clientTokenClaims{
		Iss:   s.iss,
		Sub:   clientID,
		Aud:   aud,
		Iat:   now.Unix(),
		Nbf:   now.Add(-5 * time.Second).Unix(),
		Exp:   now.Add(ttl).Unix(),
		Scope: scope,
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
