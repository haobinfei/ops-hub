package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 定时扫描没有登录态，令牌就是唯一的门。这两条断言守的是「门不能开着」。
func TestIACDriftScanRequiresToken(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.handleIACDriftScan(rec, httptest.NewRequest(http.MethodPost, "/api/v1/iac/drift/scan", strings.NewReader("{}")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未配置令牌时应 503，实际 %d", rec.Code)
	}

	s.cfg.ScanToken = "s3cret"
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/iac/drift/scan", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer wrong")
	s.handleIACDriftScan(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌应 401，实际 %d", rec.Code)
	}
}
