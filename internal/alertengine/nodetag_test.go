package alertengine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newFakeVM(t *testing.T, body string) *VMClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewVMClient(srv.URL)
}

const podInfoBody = `{"status":"success","data":{"result":[
 {"metric":{"namespace":"datastore","pod":"redis-cluster-1","node":"k8s-pr-03"},"value":[1,"1"]},
 {"metric":{"namespace":"serving","pod":"order-abc","node":"k8s-pr-01"},"value":[1,"1"]}
]}}`

func TestEnrichAddsNode(t *testing.T) {
	e := NewNodeEnricher(newFakeVM(t, podInfoBody), "k8s-test", nil)
	tags := e.Enrich(context.Background(),
		map[string]string{"namespace": "datastore", "pod": "redis-cluster-1", "job": "redis-cluster-headless"},
		[]string{"cluster=k8s-test"})
	joined := strings.Join(tags, ",")
	if !strings.Contains(joined, "node=k8s-pr-03") {
		t.Fatalf("应补出 node，实际 %v", tags)
	}
	if !strings.Contains(joined, "cluster=k8s-test") {
		t.Errorf("原有标签不能丢，实际 %v", tags)
	}
}

// 已经带 node 的不覆盖：那是规则作者明确写的，比映射准。
func TestEnrichKeepsExistingNode(t *testing.T) {
	e := NewNodeEnricher(newFakeVM(t, podInfoBody), "", nil)
	tags := e.Enrich(context.Background(),
		map[string]string{"pod": "redis-cluster-1", "node": "self-declared"}, []string{})
	if strings.Contains(strings.Join(tags, ","), "node=") {
		t.Fatalf("不应覆盖已有 node，实际 %v", tags)
	}
}

// pg-exporter 是远程探活：它的 pod 在哪跟 PG 在哪无关，
// 富化会让"采集器节点故障"抑制掉真实的数据库告警。
func TestEnrichSkipsRemoteExporter(t *testing.T) {
	e := NewNodeEnricher(newFakeVM(t, podInfoBody), "", []string{"pg-exporter"})
	tags := e.Enrich(context.Background(),
		map[string]string{"namespace": "datastore", "pod": "pg-exporter-7f9c", "job": "pg-exporter"},
		[]string{"cluster=k8s-test"})
	if len(tags) != 1 {
		t.Fatalf("跳过的 job 不应被富化，实际 %v", tags)
	}
}

// 查不到的 pod 不编造维度。
func TestEnrichUnknownPod(t *testing.T) {
	e := NewNodeEnricher(newFakeVM(t, podInfoBody), "", nil)
	tags := e.Enrich(context.Background(),
		map[string]string{"pod": "not-in-map"}, []string{"a=b"})
	if len(tags) != 1 {
		t.Fatalf("未知 pod 应原样返回，实际 %v", tags)
	}
}

// VM 挂了不能阻断投递，也不能把旧映射清空。
func TestEnrichSurvivesVMError(t *testing.T) {
	e := NewNodeEnricher(newFakeVM(t, ""), "", nil)
	tags := e.Enrich(context.Background(), map[string]string{"pod": "x"}, []string{"k=v"})
	if len(tags) != 1 {
		t.Fatalf("拉不到映射时应原样返回，实际 %v", tags)
	}
	if e.Size() != 0 {
		t.Errorf("失败时映射应保持为空，实际 %d", e.Size())
	}
}

// nil 富化器（未配置）必须是彻底的空操作。
func TestEnrichNilSafe(t *testing.T) {
	var e *NodeEnricher
	if got := e.Enrich(context.Background(), map[string]string{"pod": "x"}, []string{"k=v"}); len(got) != 1 {
		t.Fatalf("nil 富化器应原样返回，实际 %v", got)
	}
}
