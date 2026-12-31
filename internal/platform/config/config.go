// Package config 读取环境变量。所有配置项都有可用的本地默认值，
// 只有 DATABASE_URL 是必须的——启动时缺它就报错退出，不留半可用状态。
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr           string
	DatabaseURL    string
	Issuer         string
	JWTKeyDir      string
	SessionTTL     time.Duration
	AccessTokenTTL time.Duration
	RefreshTTL     time.Duration
	CodeTTL        time.Duration
	CookieSecure   bool
	AdminEmail     string
	AdminPassword  string
	WebDist        string
	AllowedOrigins []string
	// 飞书扫码登录（ADR 0009）。App ID/Secret 都非空才算启用；
	// 三个 URL 默认指官方地址，Lark 国际版或自测时用环境变量覆盖。
	FeishuAppID       string
	FeishuAppSecret   string
	FeishuAuthzURL    string
	FeishuTokenURL    string
	FeishuUserinfoURL string
	FeishuJIT         bool
}

func Load() (*Config, error) {
	c := &Config{
		Addr:              env("ADDR", ":8080"),
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		Issuer:            strings.TrimRight(env("ISSUER", "http://localhost:8080"), "/"),
		JWTKeyDir:         env("JWT_KEY_DIR", "./.keys"),
		SessionTTL:        envDur("SESSION_TTL", 12*time.Hour),
		AccessTokenTTL:    envDur("ACCESS_TOKEN_TTL", 15*time.Minute),
		RefreshTTL:        envDur("REFRESH_TOKEN_TTL", 30*24*time.Hour),
		CodeTTL:           envDur("AUTH_CODE_TTL", 5*time.Minute),
		CookieSecure:      envBool("COOKIE_SECURE", false),
		AdminEmail:        strings.ToLower(strings.TrimSpace(os.Getenv("ADMIN_EMAIL"))),
		AdminPassword:     os.Getenv("ADMIN_PASSWORD"),
		WebDist:           os.Getenv("WEB_DIST"),
		AllowedOrigins:    splitList(os.Getenv("ALLOWED_ORIGINS")),
		FeishuAppID:       strings.TrimSpace(os.Getenv("FEISHU_APP_ID")),
		FeishuAppSecret:   os.Getenv("FEISHU_APP_SECRET"),
		FeishuAuthzURL:    env("FEISHU_AUTHZ_URL", "https://accounts.feishu.cn/open-apis/authen/v1/authorize"),
		FeishuTokenURL:    env("FEISHU_TOKEN_URL", "https://accounts.feishu.cn/oauth/v3/token"),
		FeishuUserinfoURL: env("FEISHU_USERINFO_URL", "https://open.feishu.cn/open-apis/authen/v1/user_info"),
		FeishuJIT:         envBool("FEISHU_JIT", true),
	}
	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL 未设置")
	}
	if !strings.HasPrefix(c.Issuer, "http://") && !strings.HasPrefix(c.Issuer, "https://") {
		return nil, fmt.Errorf("ISSUER 必须是绝对 URL: %s", c.Issuer)
	}
	return c, nil
}

// FeishuEnabled 返回是否启用了飞书扫码登录。
// 只配一半（有 ID 没 Secret）等于没配，不启用也不报错——配置挂在 Secret 里，
// 可能还没写全，不应该卡死整个认证服务。
func (c *Config) FeishuEnabled() bool {
	return c.FeishuAppID != "" && c.FeishuAppSecret != ""
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envBool(k string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envDur(k string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.TrimRight(p, "/"))
		}
	}
	return out
}
