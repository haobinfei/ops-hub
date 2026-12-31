package auth

import "time"

const (
	RoleAdmin = "admin"
	RoleUser  = "user"

	StatusActive   = "active"
	StatusDisabled = "disabled"
)

type User struct {
	ID           string
	Email        string
	Name         string
	PasswordHash string
	FeishuOpenID string // 空 = 未绑定飞书；绑定后可用飞书扫码登录（ADR 0009）
	PlatformRole string
	Status       string
	Groups       []string
	LastLoginAt  *time.Time
	CreatedAt    time.Time
}

func (u *User) IsAdmin() bool  { return u.PlatformRole == RoleAdmin }
func (u *User) IsActive() bool { return u.Status == StatusActive }

// Capabilities 是给前端用的能力清单占位。
// authd 只回答认证与「能不能进控制台」，业务能力最终由中枢 core 的 authz 判定。
// 这里返回的 caps 仅用于前端渲染导航，接口侧仍会独立校验。
func (u *User) Capabilities() []string {
	if u.IsAdmin() {
		return []string{"*"}
	}
	return []string{"alert:read", "job:read", "release:read", "asset:read"}
}

// scopeMachine 是「可对外代表平台」的能力位。云厂商的 OIDC 联邦会用到它：
// 只有显式持有该 scope 的机密客户端，才能用 client_credentials 换 token。
const scopeMachine = "machine"

type Client struct {
	ClientID     string
	Name         string
	SecretHash   string // 空 = public client，必须 PKCE
	RedirectURIs []string
	Scopes       []string
}

func (c *Client) IsPublic() bool { return c.SecretHash == "" }

func (c *Client) AllowsRedirect(uri string) bool {
	for _, u := range c.RedirectURIs {
		if u == uri {
			return true
		}
	}
	return false
}

func (c *Client) AllowsScope(scope string) bool {
	for _, s := range c.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}
