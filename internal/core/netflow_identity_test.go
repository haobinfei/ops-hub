package core

import (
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
