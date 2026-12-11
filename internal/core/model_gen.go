package core

// model.Generator 的适配器：把「发一次问答」接到 Holmes（/api/chat）。
//
// 为什么要有这一层而不是让 model 包直接依赖 rca：
// model 包是纯领域层（生成 + 校验 + 采纳纪律），要能被单测、能被 rcad 复用。
// 它一旦 import rca，core ← rca ← model 就成了环，且 model 的测试要拖起
// 整个 rca 的配置与 HTTP 客户端。
//
// 与 rca 的调查**刻意不是同一条路**：那边是多轮带工具的调查（180s、收口、
// 方言判定），这边是**一次纯文本问答**（30s、要求直接给 JSON）。
// 复用 rca 的 callHolmes 会把这边的超时也拖到 180s，而建议生成不该让页面
// 转三分钟 —— 所以两边各一个瘦适配器，各自管各自的超时。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/model"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// holmesGenerator 是调 Holmes /api/chat 的最小实现。
type holmesGenerator struct {
	url    string
	model  string
	client *http.Client
}

// newModelGenerator 装配生成器。
//
// HOLMES_URL 为空时返回 nil（**不是**返回一个会报错的实现）：
// model.Service 用 nil 表示"不能生成"，页面据此把生成按钮置灰。
// 返回一个"能构造但一调就错"的对象，页面就没法提前知道，
// 只能等用户点了才报 503 —— 那会让人以为服务坏了。
func newModelGenerator() model.Generator {
	url := strings.TrimSpace(os.Getenv("HOLMES_URL"))
	if url == "" {
		return nil
	}
	return &holmesGenerator{
		url:   strings.TrimRight(url, "/"),
		model: envOr("HOLMES_MODEL", "deepseek"),
		// 超时略大于 model.GenTimeout（30s）：让**生成侧**先超时并给出
		// 可读的错误，而不是 HTTP 层先掐断（那样报的是 context deadline，
		// 看不出是哪一步慢）。
		client: &http.Client{Timeout: model.GenTimeout + 10*time.Second},
	}
}

// genAsk 是 /api/chat 的请求体。
//
// 刻意只有三个字段：不复用 rca 的 holmesAsk（那还带 meta / 对话历史 /
// response_format 等调查专用项）。**带 response_format 会改变输出契约**：
// 调查侧要 json_object，而这里模型直接给 JSON 正文，多一层包装会让
// runGenerate 的剥围栏逻辑对着一个不同的形状工作。
type genAsk struct {
	Ask                    string `json:"ask"`
	Model                  string `json:"model"`
	AdditionalSystemPrompt string `json:"additional_system_prompt,omitempty"`
}

// genResp 是 /api/chat 的响应。
type genResp struct {
	Analysis string `json:"analysis"`
	Detail   string `json:"detail"` // 出错时 Holmes 返回 {"detail": ...}
}

// Generate 发一次问答，返回模型正文。
//
// ⚠️ 契约：URL 为空时**必须返回错误**。model.runGenerate 拿到空串会报
// "模型返回空内容"，而真相是"模型服务根本没配" —— 排查方向会被带偏。
// 这里的 nil-receiver 判据与 CanGenerate() 同源（见 newModelGenerator）。
func (g *holmesGenerator) Generate(ctx context.Context, system, ask string) (string, error) {
	if g == nil || g.url == "" {
		return "", fmt.Errorf("未配置模型服务（HOLMES_URL 为空）")
	}
	body, err := json.Marshal(genAsk{Ask: ask, Model: g.model, AdditionalSystemPrompt: system})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("调用模型服务失败: %w", err)
	}
	defer resp.Body.Close()
	// 限 1MB：建议的正文是几十字的 JSON，1MB 已经远超合理范围；
	// 不限的话模型跑飞时这一坨会进内存。
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out genResp
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(out.Detail)
		if msg == "" {
			msg = truncateStr(string(raw), 200)
		}
		return "", fmt.Errorf("模型服务返回 %d: %s", resp.StatusCode, msg)
	}
	text := strings.TrimSpace(out.Analysis)
	if text == "" {
		// 空正文要报错而不是返回空串：返回空串的话调用方报的是
		// "模型返回空内容"，而这里能说清是 HTTP 200 但正文为空。
		return "", fmt.Errorf("模型服务返回了空正文")
	}
	logx.Ctx(ctx).Infof("生成建议：system=%d 字 ask=%d 字 → 回复 %d 字",
		len(system), len(ask), len(text))
	return text, nil
}

// truncateStr 按字符截断（报错信息里给人看原文用）。
func truncateStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
