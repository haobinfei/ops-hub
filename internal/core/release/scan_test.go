package release

import "testing"

func TestScanComponentsLockedSingle(t *testing.T) {
	src := `serving:
  chartVersion:
    next: 0.8.0
    main: 0.7.0
`
	res, err := ScanComponents([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if res.VersionModeHint != VersionModeLocked {
		t.Fatalf("hint 应为 locked：%s", res.VersionModeHint)
	}
	if len(res.Components) != 1 || res.Components[0] != (ScannedComponent{ID: "serving", NextKey: "serving.chartVersion.next", MainKey: "serving.chartVersion.main"}) {
		t.Fatalf("扫描结果不对：%+v", res.Components)
	}
}

func TestScanComponentsLockedMulti(t *testing.T) {
	src := `zhulong:
  chartVersion:
    next:
      api: 1.6.0
      web: 2.3.2
    main:
      api: 1.5.0
      gw: 0.9.0
`
	res, err := ScanComponents([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if res.VersionModeHint != VersionModeLocked {
		t.Fatalf("hint 应为 locked：%s", res.VersionModeHint)
	}
	if len(res.Components) != 3 {
		t.Fatalf("应 3 个组件（next/main 并集），实际 %+v", res.Components)
	}
	want := map[string]ScannedComponent{
		"api": {ID: "api", NextKey: "zhulong.chartVersion.next.api", MainKey: "zhulong.chartVersion.main.api"},
		"web": {ID: "web", NextKey: "zhulong.chartVersion.next.web", MainKey: "zhulong.chartVersion.main.web"},
		"gw":  {ID: "gw", NextKey: "zhulong.chartVersion.next.gw", MainKey: "zhulong.chartVersion.main.gw"},
	}
	for _, c := range res.Components {
		if w, ok := want[c.ID]; !ok || w != c {
			t.Fatalf("组件不符：%+v", c)
		}
	}
}

func TestScanComponentsIndependent(t *testing.T) {
	src := `platform:
  a:
    chartVersion:
      next: 2.2.0
      main: 2.1.0
  b:
    chartVersion:
      next: 1.8.0
      main: 1.7.0
`
	res, err := ScanComponents([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if res.VersionModeHint != VersionModeIndependent {
		t.Fatalf("hint 应为 independent：%s", res.VersionModeHint)
	}
	if len(res.Components) != 2 {
		t.Fatalf("应 2 个组件：%+v", res.Components)
	}
	if res.Components[0].ID != "a" || res.Components[0].NextKey != "platform.a.chartVersion.next" ||
		res.Components[1].ID != "b" || res.Components[1].MainKey != "platform.b.chartVersion.main" {
		t.Fatalf("扫描结果不对：%+v", res.Components)
	}
}

func TestScanComponentsEmptyAndNoChartVersion(t *testing.T) {
	for _, src := range []string{"", "foo:\n  bar: 1\n"} {
		res, err := ScanComponents([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Components) != 0 {
			t.Fatalf("无 chartVersion 应无组件：%+v", res.Components)
		}
	}
	if _, err := ScanComponents([]byte(":\n - [bad")); err == nil {
		t.Fatal("非法 yaml 应报错")
	}
}

func TestSideKeyTemplate(t *testing.T) {
	got := SideKeyTemplate("next", "zhulong.chartVersion.next.api", "api")
	if got != "zhulong.chartVersion.next.<component>" {
		t.Fatalf("模板化不对：%s", got)
	}
	// 已经带占位符 / 单组件无组件后缀 → 原样
	if got := SideKeyTemplate("next", "zhulong.chartVersion.next.<component>", "api"); got != "zhulong.chartVersion.next.<component>" {
		t.Fatalf("占位符应保留：%s", got)
	}
	if got := SideKeyTemplate("next", "serving.chartVersion.next", "serving"); got != "serving.chartVersion.next" {
		t.Fatalf("单组件不应模板化：%s", got)
	}
}

func TestFilterScannedByApp(t *testing.T) {
	comps := []ScannedComponent{
		{ID: "serving", NextKey: "serving.chartVersion.next", MainKey: "serving.chartVersion.main"},
		{ID: "api", NextKey: "zhulong.chartVersion.next.api", MainKey: "zhulong.chartVersion.main.api"},
		{ID: "a", NextKey: "platform.a.chartVersion.next", MainKey: "platform.a.chartVersion.main"},
	}
	if got := FilterScannedByApp(comps, ""); len(got) != 3 {
		t.Fatalf("appID 为空应原样返回：%+v", got)
	}
	if got := FilterScannedByApp(comps, "serving"); len(got) != 1 || got[0].ID != "serving" {
		t.Fatalf("应只留 serving：%+v", got)
	}
	if got := FilterScannedByApp(comps, "zhulong"); len(got) != 1 || got[0].ID != "api" {
		t.Fatalf("应只留 zhulong 的组件：%+v", got)
	}
	if got := FilterScannedByApp(comps, "platform"); len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("应只留 platform.a：%+v", got)
	}
	if got := FilterScannedByApp(comps, "authsphere"); len(got) != 0 {
		t.Fatalf("authsphere 不应匹配任何组件：%+v", got)
	}
	if ScannedAppID(comps[0]) != "serving" || ScannedAppID(comps[1]) != "zhulong" || ScannedAppID(comps[2]) != "platform" {
		t.Fatal("ScannedAppID 取顶层 key 不对")
	}
}

// 单侧应用（ADR 0008）：values 里 chartVersion 只有 main 键 → NextKey 留空。
func TestScanComponentsSingleSideNoNextKey(t *testing.T) {
	src := `authsphere:
  chartVersion:
    main:
      server: "0.3.2"
      web: "0.3.2"
`
	res, err := ScanComponents([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if res.VersionModeHint != VersionModeLocked {
		t.Fatalf("hint 应为 locked：%s", res.VersionModeHint)
	}
	if len(res.Components) != 2 {
		t.Fatalf("应 2 个组件：%+v", res.Components)
	}
	for _, c := range res.Components {
		if c.NextKey != "" {
			t.Fatalf("无 next 键应 NextKey 留空：%+v", c)
		}
		if c.MainKey == "" {
			t.Fatalf("MainKey 应有值：%+v", c)
		}
	}
	// 单侧单组件（标量 main）
	res, err = ScanComponents([]byte("solo:\n  chartVersion:\n    main: 1.0.0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Components) != 1 || res.Components[0].NextKey != "" || res.Components[0].MainKey != "solo.chartVersion.main" {
		t.Fatalf("单侧单组件扫描不对：%+v", res.Components)
	}
	// 只有 next 键没有 main 键（不完整）：也不能凭空造 MainKey
	res, err = ScanComponents([]byte("solo:\n  chartVersion:\n    next: 1.0.0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Components) != 1 || res.Components[0].NextKey != "solo.chartVersion.next" || res.Components[0].MainKey != "" {
		t.Fatalf("只有 next 键扫描不对：%+v", res.Components)
	}
}
