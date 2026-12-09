package logx

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestFromEnvDefaultsToJSON(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("LOG_FORMAT", "")
	cfg := FromEnv("cored")
	if cfg.Format != "json" {
		t.Errorf("默认输出格式应为 json，得到 %q", cfg.Format)
	}
	if cfg.Service != "cored" || cfg.Level != "info" {
		t.Errorf("默认配置不对: %+v", cfg)
	}
	t.Setenv("LOG_FORMAT", "text")
	if got := FromEnv("cored").Format; got != "text" {
		t.Errorf("LOG_FORMAT=text 应生效，得到 %q", got)
	}
}

func TestParseLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug, "WARN": slog.LevelWarn, "warning": slog.LevelWarn,
		"error": slog.LevelError, "": slog.LevelInfo, "乱写": slog.LevelInfo,
	}
	for in, want := range cases {
		if got := parseLevel(in); got != want {
			t.Errorf("parseLevel(%q)=%v，期望 %v", in, got, want)
		}
	}
}

// json 输出要好检索：字段可解析、service 一定在
func TestJSONOutputFields(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}).
		WithAttrs([]slog.Attr{slog.String("service", "cored")})
	l := slog.New(h)

	ctx := With(context.Background(), "request_id", "r-1", "user", "alice")
	Ctx(ctx).With().Info("建单失败") // 只为确认不 panic
	l.Error("建单失败", "err", Err(context.Canceled), "ticket", "INC-1")
	Ctx(ctx).Info("带上下文字段")

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("输出不是合法 JSON: %v\n%s", err, buf.String())
	}
	if got["service"] != "cored" {
		t.Errorf("service 字段缺失: %v", got)
	}
}

// 上下文里的字段必须出现在输出里
func TestCtxFields(t *testing.T) {
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))

	ctx := With(context.Background(), "request_id", "r-9")
	Ctx(ctx).Info("hello", "k", "v")

	out := buf.String()
	for _, want := range []string{`"request_id":"r-9"`, `"k":"v"`, `"msg":"hello"`} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %s：%s", want, out)
		}
	}
}

// Bridge 之后，老代码的 log.Printf 也要带上级别与 service
func TestBridgeCarriesLegacyLog(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewJSONHandler(&buf, nil).WithAttrs([]slog.Attr{slog.String("service", "alertd")})
	Bridge(h)
	defer slog.SetDefault(slog.Default())
	defer func() { logSetOutputStderr() }()

	// 这里刻意用标准库 log，模拟尚未迁移的代码
	stdPrintf("已加载 %d 条规则", 3)

	out := buf.String()
	if !strings.Contains(out, `"service":"alertd"`) || !strings.Contains(out, "已加载 3 条规则") {
		t.Fatalf("桥接未生效：%s", out)
	}
}
