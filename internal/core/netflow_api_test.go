package core

import (
	"encoding/json"
	"testing"
)

// 跨语言契约：agent 的 flow_to_json（agent/src/netflow.rs）输出的键名必须与
// netflowEdge 的 json tag 一致，否则解出来全是零值、落库全是空，而且不报错。
// 样本直接照 Rust 的 format! 模板手写，不依赖本实现自证。
func TestNetflowEdgeMatchesAgentJSON(t *testing.T) {
	sample := `{"proto":"tcp","direction":"out","src_ip":"10.244.3.17","src_port":51234,` +
		`"dst_ip":"10.96.45.10","dst_port":6379,"count":7,` +
		`"first_seen_ms":1767200000123,"last_seen_ms":1767200059987,` +
		`"pid":12345,"uid":0,"comm":"java","cgroup_id":987654}`

	var e netflowEdge
	if err := json.Unmarshal([]byte(sample), &e); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if e.Proto != "tcp" || e.Direction != "out" {
		t.Errorf("proto/direction 错: %+v", e)
	}
	if e.SrcIP != "10.244.3.17" || e.SrcPort != 51234 {
		t.Errorf("src 错: %+v", e)
	}
	if e.DstIP != "10.96.45.10" || e.DstPort != 6379 {
		t.Errorf("dst 错: %+v", e)
	}
	if e.Count != 7 {
		t.Errorf("count 错: %d", e.Count)
	}
	if e.FirstSeenMs != 1767200000123 || e.LastSeenMs != 1767200059987 {
		t.Errorf("时间戳错: first=%d last=%d", e.FirstSeenMs, e.LastSeenMs)
	}
	if e.PID != 12345 || e.UID != 0 || e.Comm != "java" || e.CgroupID != 987654 {
		t.Errorf("归属证据错: %+v", e)
	}
}

func TestNormalizeDirection(t *testing.T) {
	cases := map[string]string{
		"out": "out", "egress": "out", "OUT": "out",
		"in": "in", "ingress": "in", "server": "in",
		"": "", "sideways": "",
	}
	for in, want := range cases {
		if got := normalizeDirection(in); got != want {
			t.Errorf("normalizeDirection(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("abc", 32); got != "abc" {
		t.Errorf("短串不该改: %q", got)
	}
	// 20 个中文字符 = 60 字节（按 byte 会误触发），但 rune 数 20 <= 32，应原样保留。
	s := "一二三四五六七八九十一二三四五六七八九十" // 60 字节 / 20 rune
	if got := truncateRunes(s, 32); len([]rune(got)) != 20 {
		t.Errorf("rune 数未超限不该截: %q (rune=%d)", got, len([]rune(got)))
	}
	// 40 个字符 → rune 数超限，应截到 32 个字符。
	big := s + s
	if got := truncateRunes(big, 32); len([]rune(got)) != 32 {
		t.Errorf("截断应按 rune: %q (rune=%d)", got, len([]rune(got)))
	} else if !json.Valid([]byte(`"` + got + `"`)) {
		t.Errorf("截断破坏了 UTF-8: %q", got)
	}
	// 截断后必须是合法 UTF-8（按 byte 截会留下半个字符）
	if !json.Valid([]byte(`"` + truncateRunes(s, 32) + `"`)) {
		t.Errorf("截断破坏了 UTF-8: %q", truncateRunes(s, 32))
	}
}
