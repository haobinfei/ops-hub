package core

import (
	"encoding/json"
	"testing"
)

// 这个测试的载荷是 agent 实际发送的原文（agent/src/agent.rs 的 finish()）。
// 曾经因为 finished_at 被定义成 string、而 agent 发的是数字，json 解析整体失败，
// 每个 finish 都返回 400 —— 任务永远停在 leased，run 永远「运行中」，
// 而接口层只留下一句「请求格式错误」。
func TestAgentFinishPayloadParses(t *testing.T) {
	body := `{"exit_code":0,"error":"","finished_at":1796143349}`
	var req agentFinishReq
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("agent 实际发送的载荷解析失败: %v", err)
	}
	if req.ExitCode != 0 || req.Error != "" {
		t.Fatalf("解析结果不对: %+v", req)
	}

	// 失败场景也一样要能解析
	body = `{"exit_code":3,"error":"连不上 runner","finished_at":1796143349}`
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("失败载荷解析失败: %v", err)
	}
	if req.ExitCode != 3 || req.Error == "" {
		t.Fatalf("解析结果不对: %+v", req)
	}
}
