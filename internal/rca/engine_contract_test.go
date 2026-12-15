package rca

import (
	"strings"
	"testing"
)

// 引擎切换的契约：默认必须是 Holmes，只有显式配 multi_agent 才走多 Agent 服务。
//
// 为什么值得钉住：这是「升级不改变行为」的唯一保证。如果 New() 把空值或未知值
// 当成 multi_agent，那么所有没配 RCA_ENGINE 的老部署在升级后会静默改调一个新的
// 服务 —— 地址可能根本没配（AGENT_URL 空），表现为「AI 分析怎么不出了」，
// 而没人会想到是默认值变了。
func TestEngineDefaultsToHolmes(t *testing.T) {
	for _, in := range []string{"", "holmes", "HOLMES", "nonsense", "mutil_agent"} {
		cfg := Config{Engine: in}
		s := New(nil, nil, cfg)
		if s.cfg.Engine != EngineHolmes {
			t.Errorf("Engine=%q 应回退到 %s，得到 %q", in, EngineHolmes, s.cfg.Engine)
		}
	}
}

// 显式配 multi_agent 时必须原样保留 —— 不能被默认逻辑吃掉。
func TestEngineMultiAgentPreserved(t *testing.T) {
	s := New(nil, nil, Config{Engine: EngineMultiAgent})
	if s.cfg.Engine != EngineMultiAgent {
		t.Fatalf("Engine=%s 应被保留，得到 %q", EngineMultiAgent, s.cfg.Engine)
	}
}

// invoke 必须按引擎分流：multi_agent 走 callMultiAgent，其余走 callHolmes。
//
// 用源码断言而不是 mock HTTP：这个项目的实际形态是「两条协议都在线，分流点
// 只有一个」，改成 mock 反而写不动（callHolmes 与 callMultiAgent 的签名不同）。
// 断言的是 invoke 函数体里真的出现了对两者的分支调用。
func TestInvokeRoutesByEngine(t *testing.T) {
	src := readRCASrc(t, "agent_client.go")
	i := strings.Index(src, "func (s *Service) invoke(")
	if i < 0 {
		t.Fatal("找不到 invoke —— 被改名了？引擎分流点必须只有一个")
	}
	// 到下一个顶层 func 之前都是 invoke 的函数体
	body := src[i:]
	if j := strings.Index(body[1:], "\nfunc "); j >= 0 {
		body = body[:j+1]
	}
	if !strings.Contains(body, "s.cfg.Engine == EngineMultiAgent") {
		t.Error("invoke 没有按 s.cfg.Engine 判 multi_agent")
	}
	if !strings.Contains(body, "s.callMultiAgent(") {
		t.Error("invoke 的 multi_agent 分支没有调 callMultiAgent")
	}
	if !strings.Contains(body, "s.callHolmes(") {
		t.Error("invoke 的默认分支没有调 callHolmes（Holmes 必须可回退）")
	}
}

// readRCASrc 复用 conclusion_contract_test.go 里的同名 helper（读 internal/rca 源码）。
