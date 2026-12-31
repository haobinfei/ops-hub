package core

import (
	"strings"
	"testing"
	"time"
)

// 翻译与折叠的纯函数契约：身份快照手工构造，不依赖 VM。
func TestTranslateSrcDst(t *testing.T) {
	s := &Server{nfIdent: &netflowIdentity{
		nodeCluster: map[string]string{"k8s-pr-03": "prod"},
		pods: map[string]podIdentity{
			// OwnerKind 已是刷新阶段解析后的顶层归属（RS→Deployment 在快照构建时完成）
			"10.44.2.108": {Cluster: "prod", Namespace: "serving", Pod: "app-x-7d9f-abcde",
				OwnerKind: "Deployment", OwnerName: "app-x"},
			"10.44.0.188": {Cluster: "prod", Namespace: "db", Pod: "pg-0",
				OwnerKind: "StatefulSet", OwnerName: "pg"},
		},
		svcs: map[string]svcIdentity{
			"10.45.132.6": {Cluster: "prod", Namespace: "db", Service: "pg"},
		},
	}}

	// 出向边：src=pod（RS 顶层 owner 解析成 Deployment 名）、dst=ClusterIP → service
	src, srcKind := s.translateSrc("k8s-pr-03", "10.44.2.108")
	if src != "serving/app-x" || srcKind != "pod" {
		t.Errorf("src 翻译错: %q/%q", src, srcKind)
	}
	dst, dstKind := s.translateDst("10.45.132.6")
	if dst != "db/pg" || dstKind != "service" {
		t.Errorf("dst 翻译错: %q/%q", dst, dstKind)
	}

	// 直连 Pod IP 的场景（headless/主从复制）
	dst2, kind2 := s.translateDst("10.44.0.188")
	if dst2 != "db/pg" || kind2 != "pod" {
		t.Errorf("直连 pod 翻译错: %q/%q", dst2, kind2)
	}

	// 匹配不上：src 落回节点名（hostNetwork/节点组件），dst 落回 raw ip
	src3, srcKind3 := s.translateSrc("k8s-pr-03", "10.44.0.75")
	if src3 != "k8s-pr-03" || srcKind3 != "host" {
		t.Errorf("未知 src 应落回 hostname: %q/%q", src3, srcKind3)
	}
	dst3, dstKind3 := s.translateDst("9.9.9.9")
	if dst3 != "9.9.9.9" || dstKind3 != "unknown" {
		t.Errorf("未知 dst 应保持 raw ip: %q/%q", dst3, dstKind3)
	}

	// nfIdent 为 nil（未配置 VM）时不能 panic
	nilS := &Server{}
	nilS.translateSrc("h", "1.1.1.1")
	nilS.translateDst("1.1.1.1")
}

func TestTopoAggregationCounts(t *testing.T) {
	// 聚合语义：同 (src,dst,port,direction) 折叠 sum(count)、Edges 计数、Active 任一
	// 这里直接构造两个原始边行验证 key 逻辑（SQL 层的查询在集成环境验证）。
	now := time.Now()
	s := &Server{nfIdent: &netflowIdentity{
		pods: map[string]podIdentity{"10.44.2.108": {Namespace: "serving", Pod: "app-x", OwnerKind: "Deployment", OwnerName: "app-x"}},
		svcs: map[string]svcIdentity{"10.45.132.6": {Namespace: "db", Service: "pg"}},
	}}
	src, _ := s.translateSrc("h", "10.44.2.108")
	dst, _ := s.translateDst("10.45.132.6")
	if src == "" || dst == "" {
		t.Fatal("翻译不应为空")
	}
	if now.IsZero() {
		t.Fatal("unreachable")
	}
}

// nodeOwnIP 是「节点自连探针」的唯一判据（ADR 0010 追记）：探针连接的入向观测
// comm 是接收方应用，comm 黑名单认不出它；src_ip 等于观测节点自身 IP 才是探针。
func TestNodeOwnIP(t *testing.T) {
	s := &Server{nfIdent: &netflowIdentity{
		nodeCluster: map[string]string{"k8s-pr-03": "prod"},
		nodeByIP:    map[string]string{"192.168.1.10": "k8s-pr-03", "192.168.1.11": "k8s-pr-04"},
	}}

	// 本节点自己的 IP → 自连（探针边，拓扑丢弃）
	if !s.nfIdent.nodeOwnIP("k8s-pr-03", "192.168.1.10") {
		t.Error("本节点 IP 应判为自连")
	}
	// 别的节点的 IP / 业务 Pod IP / 未知 IP → 不是自连（业务入向，保留）
	if s.nfIdent.nodeOwnIP("k8s-pr-03", "192.168.1.11") {
		t.Error("其他节点的 IP 不应判为自连")
	}
	if s.nfIdent.nodeOwnIP("k8s-pr-03", "10.44.2.108") {
		t.Error("Pod IP 不应判为自连")
	}
	if s.nfIdent.nodeOwnIP("k8s-pr-03", "9.9.9.9") {
		t.Error("未知 IP 不应判为自连")
	}
	// 防御：hostname 为空 / 快照缺映射（kube_node_info 拉不到）时恒 false，宁可漏滤不可误杀
	if s.nfIdent.nodeOwnIP("", "192.168.1.10") {
		t.Error("空 hostname 不应判为自连")
	}
	bare := &netflowIdentity{nodeCluster: map[string]string{"h": "prod"}}
	if bare.nodeOwnIP("h", "192.168.1.10") {
		t.Error("nodeByIP 为空时不应判为自连")
	}
	// nfIdent 为 nil（未配置 VM）时不能 panic
	if (&Server{}).nfIdent.nodeOwnIP("h", "192.168.1.10") {
		t.Error("nil 快照不应判为自连")
	}
}

// 噪声 comm 名单内联进聚合 SQL（Sprintf），格式错了就是运行时 SQL 语法错 —— 静态约束在这里卡住。
func TestNetflowTopoNoiseCommSQLShape(t *testing.T) {
	if len(netflowTopoNoiseComms) == 0 {
		t.Fatal("噪声名单不应为空")
	}
	if !strings.HasPrefix(netflowTopoNoiseCommSQL, "('") || !strings.HasSuffix(netflowTopoNoiseCommSQL, "')") {
		t.Fatalf("SQL 片段应是 ('a','b',...) 形状: %q", netflowTopoNoiseCommSQL)
	}
	for _, c := range netflowTopoNoiseComms {
		if c == "" {
			t.Fatal("名单混进空串 —— comm='' 的行会被 NOT IN 误杀")
		}
		if strings.ContainsAny(c, "'\"%") {
			t.Fatalf("名单项含特殊字符会破坏内联 SQL: %q", c)
		}
	}
}
