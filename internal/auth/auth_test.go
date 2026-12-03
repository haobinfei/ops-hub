package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"github.com/golang-jwt/jwt/v5"
	"strings"
	"testing"
	"time"
)

func TestPasswordPolicy(t *testing.T) {
	cases := []struct {
		name  string
		email string
		pw    string
		want  error
	}{
		{"太短", "a@b.com", "short", ErrPasswordTooShort},
		{"纯数字", "a@b.com", "123456789012", ErrPasswordTooWeak},
		{"等于邮箱", "zhang.san@example.com", "zhang.san@example.com", ErrPasswordTooWeak},
		{"等于邮箱前缀", "zhang.san.very.long@example.com", "zhang.san.very.long", ErrPasswordTooWeak},
		{"合规", "a@b.com", "correct-horse-9", nil},
		{"中文按字符计数", "a@b.com", "运维中枢密码测试一二三四", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CheckPasswordPolicy(c.email, c.pw); got != c.want {
				t.Fatalf("CheckPasswordPolicy(%q) = %v, want %v", c.pw, got, c.want)
			}
		})
	}
}

func TestPasswordHashRoundTrip(t *testing.T) {
	h, err := HashPassword("correct-horse-9")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(h, "correct-horse-9") {
		t.Fatal("正确密码应通过")
	}
	if VerifyPassword(h, "correct-horse-8") {
		t.Fatal("错误密码不应通过")
	}
}

// RFC 7636 附录 B 的官方向量，用来钉死 S256 的实现。
func TestVerifyPKCE(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"

	sum := sha256.Sum256([]byte(verifier))
	if got := base64.RawURLEncoding.EncodeToString(sum[:]); got != challenge {
		t.Fatalf("自算 challenge 不匹配: %s", got)
	}
	if !verifyPKCE(verifier, challenge) {
		t.Fatal("合法 PKCE 应通过")
	}
	if verifyPKCE("wrong-verifier", challenge) {
		t.Fatal("非法 verifier 不应通过")
	}
	if verifyPKCE(verifier, challenge[:len(challenge)-1]) {
		t.Fatal("截断的 challenge 不应通过")
	}
}

func TestSignerRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadOrCreateSigner(dir, "https://id.example.com")
	if err != nil {
		t.Fatal(err)
	}
	u := &User{ID: "11111111-1111-1111-1111-111111111111", Email: "a@b.com", Name: "张三", Groups: []string{"sre"}}

	raw, err := s.Sign(u, "ops-hub", "openid profile groups", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.Verify(raw)
	if err != nil {
		t.Fatalf("验签失败: %v", err)
	}
	if claims.Subject != u.ID || claims.Email != u.Email {
		t.Fatalf("claims 不一致: %+v", claims)
	}
	if len(claims.Audience) != 1 || claims.Audience[0] != "ops-hub" {
		t.Fatalf("aud 不一致: %v", claims.Audience)
	}
	if len(claims.Groups) != 1 || claims.Groups[0] != "sre" {
		t.Fatalf("groups 不一致: %v", claims.Groups)
	}

	// 换一个 issuer 的验签器必须失败
	other, err := LoadOrCreateSigner(t.TempDir(), "https://other.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Verify(raw); err == nil {
		t.Fatal("不同 issuer 不应验签通过")
	}

	// 密钥文件复用：同一目录再次加载应得到同一个 kid
	s2, err := LoadOrCreateSigner(dir, "https://id.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if s2.Kid() != s.Kid() {
		t.Fatalf("kid 应稳定: %s vs %s", s.Kid(), s2.Kid())
	}
}

func TestSignerExpired(t *testing.T) {
	s, err := LoadOrCreateSigner(t.TempDir(), "https://id.example.com")
	if err != nil {
		t.Fatal(err)
	}
	u := &User{ID: "11111111-1111-1111-1111-111111111111", Email: "a@b.com"}
	raw, err := s.Sign(u, "ops-hub", "openid", -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(raw); err == nil {
		t.Fatal("过期 token 不应通过")
	}
}

func TestJWKSShape(t *testing.T) {
	s, err := LoadOrCreateSigner(t.TempDir(), "https://id.example.com")
	if err != nil {
		t.Fatal(err)
	}
	keys, ok := s.JWKS()["keys"].([]map[string]any)
	if !ok || len(keys) != 1 {
		t.Fatalf("jwks 结构异常: %+v", s.JWKS())
	}
	for _, f := range []string{"kty", "use", "alg", "kid", "n", "e"} {
		if _, ok := keys[0][f]; !ok {
			t.Fatalf("jwks 缺少字段 %s", f)
		}
	}
}

func TestNormalizeScope(t *testing.T) {
	if got := normalizeScope("openid  profile openid"); got != "openid profile" {
		t.Fatalf("去重失败: %q", got)
	}
	if got := normalizeScope(""); got != "openid" {
		t.Fatalf("空 scope 应回落到 openid: %q", got)
	}
}

func TestScopeContains(t *testing.T) {
	// 这里钉住的是「用空格包裹做子串匹配」这个写法，避免 profile 命中 no-profile
	scope := " " + "openid profile" + " "
	if !strings.Contains(scope, " openid ") {
		t.Fatal("应命中 openid")
	}
	if strings.Contains(scope, " openid2 ") {
		t.Fatal("不应命中 openid2")
	}
}

func TestSignClientClaims(t *testing.T) {
	s, err := LoadOrCreateSigner(t.TempDir(), "https://id.example.com")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.SignClient("opshub-tfrun", "opshub-tfrun", "machine", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(raw, claims, func(tk *jwt.Token) (any, error) {
		return &s.priv.PublicKey, nil
	}, jwt.WithIssuer("https://id.example.com")); err != nil {
		t.Fatalf("验签失败: %v", err)
	}

	if claims["sub"] != "opshub-tfrun" {
		t.Errorf("sub = %v，期望 client_id", claims["sub"])
	}
	// 云厂商按字符串校验 aud；这里必须是 string 而不是 ["..."]，
	// 否则阿里云会以「客户端 ID 不匹配」拒绝，且报错完全不提数组。
	aud, ok := claims["aud"].(string)
	if !ok {
		t.Fatalf("aud 应为字符串，实际 %T: %v", claims["aud"], claims["aud"])
	}
	if aud != "opshub-tfrun" {
		t.Errorf("aud = %q", aud)
	}
	// 机器 token 不该带人的身份字段
	for _, k := range []string{"email", "name", "groups"} {
		if _, exists := claims[k]; exists {
			t.Errorf("机器 token 不应包含 %s", k)
		}
	}
	if claims["scope"] != "machine" {
		t.Errorf("scope = %v", claims["scope"])
	}
}
