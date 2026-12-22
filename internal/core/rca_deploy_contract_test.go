package core

// 多 Agent 引擎的**部署装配**断言。
//
// 为什么需要这一层：RCA_ENGINE 这个开关贯穿四个地方，而它们分叉的后果
// 全都是**静默的**（没有一处会报错，只会让某个功能不工作）：
//
//	cored  读它决定 URL/模型/共享密钥 → 判「是否启用」、能不能调 /v1/verify
//	rcad   读它决定调 Holmes 还是 Agent 服务
//	compose/helm 把值递进去 → 少一个变量，进程里读到的是空
//
// 本项目已经栽过同一类的坑：配置项在代码里读了、在 .env.example 里写了，
// 但 Helm 没往下传 —— 本地跑得好好的，上集群后功能静默消失。
// 没有真连库/真起集群的测试，所以到这里为止：断言"这一行确实在"。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCoreDeployPassesAgentToken 断言 cored 的部署清单里有 AGENT_SHARED_SECRET。
//
// 这条对应一个很具体的失效：cored 的审批/拒绝/验收路径都要调 Agent 服务，
// 而 Agent 的 X-Agent-Token 校验开着（生产必然开着）。少了这个变量，
// cored 发出去的是空 header → 401 → 表现是「点批准没反应」，而 rcad 一切正常
// （rcad 有自己的那份变量）。排查时看着两个进程读同一个配置却只有一个坏，
// 是最容易走错方向的那类问题。
//
// 三个部署面都要有（helm 的 core、helm 的 rcad、compose 的 agent 端），
// 因为它们的**来源必须一致**：两处各配一个值就等于两边密钥不同，
// 症状仍然是 401。
func TestCoreDeployPassesAgentToken(t *testing.T) {
	root := repoRoot(t)
	coreTpl := filepath.Join(root, "deploy/helm/ops-hub/templates/deployment-core.yaml")
	raw, err := os.ReadFile(coreTpl)
	if err != nil {
		t.Fatalf("读 cored 部署模板失败（%s）：%v —— 路径变了必须改这里", coreTpl, err)
	}
	src := string(raw)
	for _, want := range []struct{ kw, why string }{
		{"RCA_ENGINE", "cored 必须读引擎开关：只读 HOLMES_URL 的话，切 multi_agent 后 " +
			"cored 会把 RCA 判成「未启用」，前端入口消失、接口 503 —— 而 rcad 跑得好好的"},
		{"AGENT_URL", "cored 要知道 Agent 服务地址（校验提案与调 /v1/verify 都用它）"},
		{"AGENT_MODEL", "多 Agent 的模型名走 litellm 全名；套用 Holmes 的裸别名会让每次调用都报 provider 未找到"},
		{"AGENT_SHARED_SECRET", "cored 调 Agent 要带共享密钥，否则被 401 拒掉：" +
			"表现是「点批准没反应 / 司命从不回执」，而 rcad 那边一切正常"},
	} {
		if !strings.Contains(src, want.kw) {
			t.Errorf("deployment-core.yaml 缺少 %s：%s", want.kw, want.why)
		}
	}
	// 反向：这几个变量必须取自同一组 values（opsHub.rcad.*），
	// 各配一个值等于两边密钥/地址不同 —— 症状仍然是 401 或连不上。
	if !strings.Contains(src, ".Values.opsHub.rcad.engine") {
		t.Error("cored 的 RCA_ENGINE 必须取 opsHub.rcad.engine —— " +
			"与 rcad 取同一处，否则两个进程会按不同引擎解析同一个开关")
	}
	if !strings.Contains(src, ".Values.opsHub.rcad.agentSharedSecret") {
		t.Error("cored 的 AGENT_SHARED_SECRET 必须取 opsHub.rcad.agentSharedSecret：" +
			"另起一个 values 键会让两端密钥不同，症状是 401")
	}
}

// TestRCadAndCoreShareAgentValues 断言两个进程的 Agent 装配**同源**。
//
// 这一条挡的是"给 cored 抄了一份、把 rcad 忘在一边"（或反过来）：
// 两端读同一个 Agent 服务，地址/模型/密钥必须一致，而它们分散在两个
// 模板文件里 —— 改动其中一个时另一个不会报任何错。
func TestRCadAndCoreShareAgentValues(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s 失败：%v —— 路径变了必须改这里", rel, err)
		}
		return string(raw)
	}
	coreTpl := read("deploy/helm/ops-hub/templates/deployment-core.yaml")
	rcadTpl := read("deploy/helm/ops-hub/templates/deployment-rcad.yaml")

	// 两边都必须引用同一组 values 键。少一处就等于那个进程读空值。
	for _, key := range []string{
		".Values.opsHub.rcad.engine",
		".Values.opsHub.rcad.agentURL",
		".Values.opsHub.rcad.agentSharedSecret",
	} {
		if !strings.Contains(coreTpl, key) {
			t.Errorf("deployment-core.yaml 没引用 %s", key)
		}
		if !strings.Contains(rcadTpl, key) {
			t.Errorf("deployment-rcad.yaml 没引用 %s —— "+
				"两端读同一个 Agent 服务，装配不同源就等于其中一个坏", key)
		}
	}
}

// TestValuesDefineEveryReferencedField 断言 values 里定义了模板引用的字段。
//
// Helm 里引用一个不存在的 key 不会报错，只会渲染成空 —— 于是"配了引擎
// 但地址是空的"这种状态完全看不出来（`.Values.x.y | quote` 得到 `""`）。
// 这条把"模板引用的 key"与"values 里定义的 key"对齐。
func TestValuesDefineEveryReferencedField(t *testing.T) {
	root := repoRoot(t)
	vals, err := os.ReadFile(filepath.Join(root, "deploy/helm/ops-hub/values.yaml"))
	if err != nil {
		t.Fatalf("读 values.yaml 失败：%v", err)
	}
	// 引擎相关的五个键必须都在 values 里显式定义（不能让 Helm 渲染成空串）。
	for _, k := range []string{"engine:", "agentURL:", "agentModel:", "agentSharedSecret:"} {
		if !strings.Contains(string(vals), k) {
			t.Errorf("values.yaml 里没有显式定义 %q —— "+
				"Helm 引用未定义的 key 只会渲染成空串，不报错；"+
				"症状是「配了引擎但地址为空」而完全看不出来", k)
		}
	}
}

// TestComposeDefinesAgentSecretForBothSides 断言本地 compose 两端都有密钥变量。
//
// compose 里只有 rca-agent 这一个服务读 AGENT_SHARED_SECRET（cored 跑在
// host 上、用 .env 注入），所以这里断言的是"rca-agent 侧读的变量名
// 与 .env.example 里给出的名字一致"。
//
// 名字不一致是最隐蔽的一种：两端都"配了"，但一个在 AGENT_SHARED_SECRET、
// 另一个在别的名字，表现为 401，而人会以为"我不是配了吗"。
func TestComposeDefinesAgentSecretForBothSides(t *testing.T) {
	root := repoRoot(t)
	compose, err := os.ReadFile(filepath.Join(root, "docker-compose.yml"))
	if err != nil {
		t.Fatalf("读 docker-compose.yml 失败：%v", err)
	}
	envExample, err := os.ReadFile(filepath.Join(root, ".env.example"))
	if err != nil {
		t.Fatalf("读 .env.example 失败：%v", err)
	}
	// 变量名必须逐字一致（都在 AGENT_SHARED_SECRET 这个名字上）。
	const name = "AGENT_SHARED_SECRET"
	if !strings.Contains(string(compose), name) {
		t.Errorf("docker-compose.yml 里没有 %s —— 本地起 rca-agent 时它读不到密钥", name)
	}
	if !strings.Contains(string(envExample), name) {
		t.Errorf("`.env.example` 里没有 %s —— 用的人不知道该配哪个变量；"+
			"两端变量名不一致的症状是 401，而人会以为自己已经配过了", name)
	}
}

// repoRoot 从 internal/core 测试目录回到仓库根。
func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("取工作目录失败: %v", err)
	}
	root := filepath.Join(wd, "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("从 %s 往上两级不是仓库根（找不到 go.mod）：%v", wd, err)
	}
	return root
}

// TestShadowEngineDeployWiring 断言影子引擎（rca-agent）的部署装配齐全。
//
// 影子模式要在线上跑起来，少一环都会变成「页面永远没有影子结论」：
//
//	helm values 的 shadowEngine → rcad 的 RCA_SHADOW_ENGINE → rcad 代码；
//	rca-agent 的 Deployment/Service 名字与端口要和 agentURL 对得上；
//	模型的网关地址与密钥要能进 rca-agent 容器；
//	CI 要真的构建 rca-agent 镜像并把 tag 回写到 chart。
func TestShadowEngineDeployWiring(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s 失败：%v —— 文件被改名/删掉了必须改这里", rel, err)
		}
		return string(raw)
	}

	rcadTpl := read("deploy/helm/ops-hub/templates/deployment-rcad.yaml")
	if !strings.Contains(rcadTpl, "RCA_SHADOW_ENGINE") {
		t.Error("deployment-rcad.yaml 缺 RCA_SHADOW_ENGINE —— 影子模式在线上没有入口")
	}
	if !strings.Contains(rcadTpl, ".Values.opsHub.rcad.shadowEngine") {
		t.Error("deployment-rcad.yaml 的 RCA_SHADOW_ENGINE 未取自 opsHub.rcad.shadowEngine")
	}

	vals := read("deploy/helm/ops-hub/values.yaml")
	for _, kw := range []string{"shadowEngine:", "rcaAgentImage:", "rcaAgent:", "litellmApiKey:", "litellmApiBase:"} {
		if !strings.Contains(vals, kw) {
			t.Errorf("values.yaml 缺少 %q —— Helm 引用未定义的 key 只会渲染成空串", kw)
		}
	}

	agentTpl := read("deploy/helm/ops-hub/templates/deployment-rca-agent.yaml")
	for _, kw := range []string{
		"image: {{ .Values.opsHub.rcaAgentImage }}",
		"AGENT_SHARED_SECRET", ".Values.opsHub.rcad.agentSharedSecret",
		"DEFAULT_MODEL", "LITELLM_API_BASE", "LITELLM_API_KEY",
		"VM_QUERY_URL", "LOKI_URL", "/healthz",
	} {
		if !strings.Contains(agentTpl, kw) {
			t.Errorf("deployment-rca-agent.yaml 缺少 %q", kw)
		}
	}

	svcTpl := read("deploy/helm/ops-hub/templates/service-rca-agent.yaml")
	if !strings.Contains(svcTpl, "name: ops-hub-rca-agent") {
		t.Error("service-rca-agent.yaml 的 Service 名不是 ops-hub-rca-agent —— 与 agentURL 对不上就连不到")
	}
	if !strings.Contains(svcTpl, "port: 8090") {
		t.Error("service-rca-agent.yaml 端口不是 8090 —— 与 agentURL 对不上")
	}
	if !strings.Contains(vals, `agentURL: "http://ops-hub-rca-agent:8090"`) {
		t.Error("values.yaml 的 agentURL 与 Service 名/端口不一致")
	}

	ci := read(".github/workflows/ci.yml")
	for _, kw := range []string{"RCA_AGENT_IMAGE", "file: ./rca-agent/Dockerfile", "ops-hub-rca-agent:"} {
		if !strings.Contains(ci, kw) {
			t.Errorf("ci.yml 缺少 %q —— rca-agent 镜像不会构建/不会回写 tag", kw)
		}
	}
}
