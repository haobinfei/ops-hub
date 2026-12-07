package discover

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseRepoURL(t *testing.T) {
	r, err := ParseRepoURL("https://gitlab.ss-vip.cn/17853309409/ops-infra.git")
	if err != nil {
		t.Fatal(err)
	}
	if r.Base != "https://gitlab.ss-vip.cn" || r.ProjectPath != "17853309409/ops-infra" || r.Name != "ops-infra" {
		t.Fatalf("解析不对: %+v", r)
	}
	// SSH 形式要明确拒绝：平台扫描用 HTTPS + token，不碰私钥
	if _, err := ParseRepoURL("git@gitlab.ss-vip.cn:a/b.git"); err == nil {
		t.Fatal("SSH 地址应被拒绝")
	}
}

func TestScanFindsOnlyBackendDirs(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/projects/1/infra/repository/tree":
			// 三个目录：两个根模块、一个普通 module
			fmt.Fprint(w, `[
				{"path":"aliyun/dev/ecs/versions.tf","type":"blob"},
				{"path":"aliyun/dev/ecs/main.tf","type":"blob"},
				{"path":"modules/net/versions.tf","type":"blob"},
				{"path":"smoke/basic/versions.tf","type":"blob"}
			]`)
		case r.URL.Path == "/api/v4/projects/1/infra/repository/files/aliyun/dev/ecs/versions.tf/raw":
			fmt.Fprint(w, `terraform {
  backend "s3" {}
}
`)
		case r.URL.Path == "/api/v4/projects/1/infra/repository/files/modules/net/versions.tf/raw":
			fmt.Fprint(w, `terraform { required_providers { alicloud = {} } }`)
		case r.URL.Path == "/api/v4/projects/1/infra/repository/files/smoke/basic/versions.tf/raw":
			fmt.Fprint(w, "terraform {\n  backend \"s3\" {}\n}")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient("tok")
	c.HC = srv.Client()
	repo := Repo{Base: srv.URL, ProjectPath: "1/infra", Name: "infra"}
	mods, err := c.Scan(context.Background(), repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(mods) != 2 {
		t.Fatalf("应识别 2 个根模块，实际 %d: %+v", len(mods), mods)
	}
	for _, m := range mods {
		if m.Path == "modules/net" {
			t.Fatal("modules/ 下的目录不该被当成根模块")
		}
	}
}

func TestHasBackendBlock(t *testing.T) {
	cases := []struct {
		src  string
		want bool
	}{
		{"terraform {\n  backend \"s3\" {}\n}", true},
		{"terraform {\n  backend \"s3\" {\n    bucket = \"x\"\n  }\n}", true},
		{"terraform { required_providers {} }", false},
		{"# backend \"s3\" {}\nterraform {}", false},
	}
	for _, c := range cases {
		if got := hasBackendBlock(c.src); got != c.want {
			t.Errorf("hasBackendBlock(%q) = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestEnvFromPath(t *testing.T) {
	if e, err := EnvFromPath("aliyun/prod/network"); err != nil || e != "prod" {
		t.Fatalf("prod: %v %v", e, err)
	}
	if _, err := EnvFromPath("modules/net"); err == nil {
		t.Fatal("推不出环境时应报错，而不是瞎猜")
	}
}
