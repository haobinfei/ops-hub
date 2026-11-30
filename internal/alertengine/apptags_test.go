package alertengine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 一个假 VM，按查询里出现的指标名返回不同结果
func newCatalogVM(t *testing.T) *VMClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		switch {
		case strings.Contains(q, "kube_pod_labels"):
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[
			 {"metric":{"namespace":"serving","pod":"order-abc","label_platform_io_app_id":"serving","label_platform_io_service":"order","label_platform_io_owner":"serving-team"},"value":[1,"1"]},
			 {"metric":{"namespace":"serving","pod":"order-xyz","label_platform_io_app_id":"serving","label_platform_io_service":"order","label_platform_io_owner":"serving-team"},"value":[1,"1"]}
			]}}`))
		case strings.Contains(q, "kube_deployment_labels"):
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[
			 {"metric":{"namespace":"serving","deployment":"payment","label_platform_io_app_id":"serving","label_platform_io_service":"payment","label_platform_io_owner":"serving-team"},"value":[1,"1"]}
			]}}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	return NewVMClient(srv.URL)
}

func TestAppEnrichByPod(t *testing.T) {
	e := NewAppEnricher(newCatalogVM(t), "k8s-test")
	labels := map[string]string{"namespace": "serving", "pod": "order-abc"}
	e.Enrich(context.Background(), labels)

	if labels[lblAppID] != "serving" || labels[lblAppService] != "order" || labels[lblAppOwner] != "serving-team" {
		t.Fatalf("按 pod 富化失败: %v", labels)
	}
}

// 应用指标按 service 聚合时没有 pod，要走 deployment 映射
func TestAppEnrichByService(t *testing.T) {
	e := NewAppEnricher(newCatalogVM(t), "k8s-test")
	labels := map[string]string{"namespace": "serving", "service": "payment"}
	e.Enrich(context.Background(), labels)

	if labels[lblAppID] != "serving" || labels[lblAppService] != "payment" {
		t.Fatalf("按 service 富化失败: %v", labels)
	}
}

// 规则自带 app-id 时不能覆盖
func TestAppEnrichDoesNotOverride(t *testing.T) {
	e := NewAppEnricher(newCatalogVM(t), "k8s-test")
	labels := map[string]string{"namespace": "serving", "pod": "order-abc", lblAppID: "explicit"}
	e.Enrich(context.Background(), labels)
	if labels[lblAppID] != "explicit" {
		t.Fatalf("不该覆盖规则自带的值: %v", labels[lblAppID])
	}
}

// 查不到就不编造
func TestAppEnrichSkipsUnknown(t *testing.T) {
	e := NewAppEnricher(newCatalogVM(t), "k8s-test")
	labels := map[string]string{"namespace": "other", "pod": "nobody"}
	e.Enrich(context.Background(), labels)
	if _, ok := labels[lblAppID]; ok {
		t.Fatalf("查不到不该写标签: %v", labels)
	}
}

func TestTicketFingerprintIncludesRule(t *testing.T) {
	a := Event{Rule: Rule{ID: "rule-a"}, Fingerprint: "54a5180e6074ca39"}
	b := Event{Rule: Rule{ID: "rule-b"}, Fingerprint: "54a5180e6074ca39"}
	if ticketFingerprint(a) == ticketFingerprint(b) {
		t.Fatalf("不同规则不能共用同一个工单指纹: %s", ticketFingerprint(a))
	}
	if !strings.HasPrefix(ticketFingerprint(a), "rule-a/") {
		t.Fatalf("格式不对: %s", ticketFingerprint(a))
	}
}
