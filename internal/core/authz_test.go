package core

import "testing"

func TestIdentityCan(t *testing.T) {
	admin := &Identity{Caps: []string{"*"}}
	viewer := &Identity{Caps: []string{"job:read", "release:read"}}
	none := &Identity{}

	cases := []struct {
		name string
		id   *Identity
		cap  string
		want bool
	}{
		{"管理员通配", admin, "job:approve", true},
		{"管理员对任意能力", admin, "asset:write", true},
		{"只读不能执行", viewer, "job:execute", false},
		{"只读能看作业", viewer, "job:read", true},
		{"空能力什么都做不了", none, "job:read", false},
		{"空能力要求退化为放行", none, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.id.Can(c.cap); got != c.want {
				t.Fatalf("Can(%q) = %v, want %v", c.cap, got, c.want)
			}
		})
	}
}

func TestIdentityCacheTTL(t *testing.T) {
	c := newIdentityCache(0) // 立即过期
	c.put("k", &Identity{Email: "a@b.com"})
	if _, ok := c.get("k"); ok {
		t.Fatal("TTL 为 0 时应立即过期")
	}
}
