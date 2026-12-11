package model

// M7 配置生成：US-801（playbook 初稿）/ US-802（规则映射）/ US-803（分支条件）。
//
// 三者的**结构完全相同**：拼输入 → 调模型 → 解析 JSON → 校验 → 落成 pending 建议。
// 所以共用一条路径（generate），差异只在 prompt 与 payload 形状 ——
// 各写一遍的话，超时、空结论、JSON 解析失败这三处的处理会慢慢走偏，
// 而"某一路的 JSON 解析失败被当成成功"是静默失效里最难查的一种。
//
// 这一层**不碰 HTTP**：调用方（core 的接口或 rcad 的 worker）把结果拿去落库。
// 模型服务不可用时返回错误，由调用方决定是报 503 还是记日志 ——
// 与 rca 包"模型是增强项、不是入口依赖"的纪律一致。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Generator 调模型生成建议所需的最小能力。
//
// 用接口而不是直接依赖 rca.Service：model 包不该认识 rca 的 Config/Service
// （那会形成 core ← rca ← model 的环）。core 侧用一个薄适配器实现它。
type Generator interface {
	// Generate 发一次纯文本问答，返回模型正文。
	// impl 必须保证：URL 为空时返回错误（不是空串），否则下面的解析会把
	// 空串当成"模型返回了空内容"，而真相是"模型服务根本没配"。
	Generate(ctx context.Context, system, ask string) (string, error)
}

// genRequest 一次生成的输入。
type genRequest struct {
	kind   Kind
	target string
	system string
	ask    string
	// inputs 冻结输入快照：生成时看到的输入。落库后模型换了仍能复盘。
	inputs Payload
}

// generated 一次生成的结果（尚未落库）。
type generated struct {
	Payload    Payload
	Rationale  string
	Confidence *float64
	Inputs     Payload
}

// runGenerate 是三类生成共用的执行路径。
//
// mustBeObject 断言模型返回的是一个 JSON 对象（不是数组、不是字符串）——
// 少了它会得到 "json: cannot unmarshal array into Go value of type ..."，
// 而那个报错让人以为是解析代码写错了。
func runGenerate(ctx context.Context, g Generator, req genRequest) (generated, error) {
	if g == nil {
		return generated{}, fmt.Errorf("未配置模型服务，无法生成建议")
	}
	raw, err := g.Generate(ctx, req.system, req.ask)
	if err != nil {
		return generated{}, err
	}
	// 模型常带 markdown 代码块包裹，尽管 prompt 明说不要。
	// 不剥的话 json.Unmarshal 直接失败，而"模型没照格式来"会被报成"生成失败"，
	// 排查方向变成去看模型，实际只需剥一层围栏。
	raw = stripCodeFence(raw)
	if strings.TrimSpace(raw) == "" {
		return generated{}, fmt.Errorf("模型返回空内容")
	}

	var obj Payload
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&obj); err != nil {
		return generated{}, fmt.Errorf("模型返回的不是 JSON 对象: %w（原文前 200 字：%s）",
			err, truncateRunes(raw, 200))
	}

	payload, rationale, confidence, err := pickPayload(req.kind, obj)
	if err != nil {
		return generated{}, err
	}
	// 校验在**入库前**做：非法 payload 存进去的表现是
	// "页面上有一条建议、点采纳得到 200、而目标表什么也没变"。
	if err := ValidatePayload(req.kind, ActionOf(req.kind, payload), payload); err != nil {
		return generated{}, err
	}
	if req.inputs == nil {
		req.inputs = Payload{}
	}
	return generated{Payload: payload, Rationale: rationale, Confidence: confidence, Inputs: req.inputs}, nil
}

// envelope 是三类生成共用的模型输出外形。
//
// 三类都要"内容 + 理由 + 置信度"，所以定同一套外层字段：
//
//	{"payload": {...}, "rationale": "...", "confidence": 0.8}
//
// 把 payload 嵌一层而不是让它当顶层，是为了让 rationale/confidence
// 永远不会与 payload 里的字段重名（比如 playbook 的 payload 里有 name，
// 顶层扁平的话 name 到底属于哪个？）。
type envelope struct {
	Payload    Payload  `json:"payload"`
	Rationale  string   `json:"rationale"`
	Confidence *float64 `json:"confidence"`
}

// pickPayload 从模型输出里取 payload / rationale / confidence。
//
// 容忍两种外形（嵌套 envelope 与扁平顶层）：
// 模型经常无视"嵌一层"的指示直接给扁平的。两种都接住，但**校验一视同仁** ——
// 容忍外形不等于放行内容，ValidatePayload 仍在后面把关。
func pickPayload(kind Kind, obj Payload) (Payload, string, *float64, error) {
	var env envelope
	if raw, ok := obj["payload"]; ok {
		// 嵌套形态：payload 必须是对象。
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, "", nil, fmt.Errorf("%s 建议的 payload 必须是对象，模型给的是 %T", kind, raw)
		}
		env.Payload = Payload(m)
		if s, ok := obj["rationale"].(string); ok {
			env.Rationale = s
		}
		env.Confidence = toConfidence(obj["confidence"])
		return env.Payload, env.Rationale, env.Confidence, nil
	}
	// 扁平形态：整个对象就是 payload，但要把 envelope 的元字段摘出去
	// （不摘的话它们会被当成 payload 的字段，页面上会多出两个莫名其妙的列）。
	flat := Payload{}
	for k, v := range obj {
		switch k {
		case "rationale":
			if s, ok := v.(string); ok {
				env.Rationale = s
			}
		case "confidence":
			env.Confidence = toConfidence(v)
		default:
			flat[k] = v
		}
	}
	if len(flat) == 0 {
		return nil, "", nil, fmt.Errorf("%s 建议的 payload 为空（模型只给了理由或什么都没给）", kind)
	}
	return flat, env.Rationale, env.Confidence, nil
}

// toConfidence 容错地取置信度。
//
// **取不到就返回 nil，不返回 0.5**：与迁移 0054 的注释同一口径 ——
// "模型没给"与"给了 0.5"是两件事，默认值会把前者伪装成后者，
// 而一致率统计要把二者区分开。
//
// 归一规则：> 1 一律当百分数（80 → 0.8）。模型确实有给 0~100 的习惯，
// 不归一页面上会显示 8000%。
//
// ⚠️ 如实记录一处**固有的歧义**：(1,2) 区间说不清。模型给 1.5 时，
// 它可能是"1.5%"（百分数写法）也可能是"想写 1.0 写错了"。这里选**按百分数**，
// 因为它不会把模型的不确定性说得比实际更小 —— 显示 1.5% 是保守的，
// 显示 100% 是替模型打包票。这个数只用于展示，不参与采纳判据，
// 所以保守方向的误读代价可控。
func toConfidence(v any) *float64 {
	switch n := v.(type) {
	case float64:
		if n > 1 {
			n = n / 100
		}
		if n < 0 {
			n = 0
		}
		if n > 1 {
			n = 1
		}
		return &n
	case string:
		var f float64
		if _, err := fmt.Sscanf(strings.TrimSpace(n), "%g", &f); err == nil {
			return toConfidence(f)
		}
	}
	return nil
}

// stripCodeFence 剥掉 ```json ... ``` 围栏。
func stripCodeFence(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "```") {
		return t
	}
	// 去掉首行（``` 或 ```json）
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[i+1:]
	} else {
		return t
	}
	if i := strings.LastIndex(t, "```"); i >= 0 {
		t = t[:i]
	}
	return strings.TrimSpace(t)
}

// truncateRunes 按**字符**截断（不是字节）。
//
// 按字节截会切碎多字节字符，报错信息变成乱码 ——
// 而这段文字是给人看原文用的。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
