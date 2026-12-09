package core

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// 请求里能看到下游日志带上的 request_id，且响应头回填
func TestRequestLogInjectsID(t *testing.T) {
	var buf strings.Builder
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	var seenID string
	h := withRequestLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenID = requestIDFromCtx(r.Context())
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	}))

	req := httptest.NewRequest("POST", "/api/v1/tickets", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if seenID == "" {
		t.Fatal("下游应能从 ctx 取到 request_id")
	}
	if got := rec.Header().Get("X-Request-ID"); got != seenID {
		t.Errorf("响应头 X-Request-ID=%q，与 ctx 里的 %q 不一致", got, seenID)
	}
	out := buf.String()
	if !strings.Contains(out, "request_id="+seenID) {
		t.Errorf("access log 缺少 request_id：%s", out)
	}
	if !strings.Contains(out, "level=ERROR") {
		t.Errorf("5xx 应按 ERROR 记：%s", out)
	}
}

// 上游带了 X-Request-ID 就沿用，便于跨服务串联
func TestRequestLogUsesUpstreamID(t *testing.T) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	var seen string
	h := withRequestLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = requestIDFromCtx(r.Context())
	}))
	req := httptest.NewRequest("GET", "/api/v1/alerts", nil)
	req.Header.Set("X-Request-ID", "up-1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != "up-1" {
		t.Errorf("应沿用上游 request id，得到 %q", seen)
	}
}

// 健康检查不写 access log
func TestHealthzSkipped(t *testing.T) {
	var buf strings.Builder
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	h := withRequestLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	if buf.Len() != 0 {
		t.Errorf("/healthz 不该产生日志：%s", buf.String())
	}
}

// handler 里用 logx.Ctx(r.Context()) 打的日志必须带上同一个 request_id
func TestHandlerLogCarriesRequestID(t *testing.T) {
	var buf strings.Builder
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))

	var id string
	h := withRequestLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id = requestIDFromCtx(r.Context())
		logx.Ctx(r.Context()).Error("查库失败", "err", errors.New("boom"))
		w.WriteHeader(http.StatusInternalServerError)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/alerts", nil))

	out := buf.String()
	if id == "" || !strings.Contains(out, `"request_id":"`+id+`"`) {
		t.Fatalf("业务日志没带上 request_id: %s", out)
	}
	if !strings.Contains(out, "查库失败") {
		t.Errorf("业务日志丢失: %s", out)
	}
}
