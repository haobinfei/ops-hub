package core

// 建议 payload → 目标表类型的转换（采纳落地用）。
//
// 单独一个文件：这些转换是"建议内容"与"配置表结构"之间的**唯一接口**，
// 散在 handler 里会让"改配置表结构时忘了同步这边"变成静默失效 ——
// 而它的失效形态是"采纳成功、配置没变"。

import (
	"errors"
	"strings"

	"github.com/haobinfei/ops-hub/internal/model"
	"github.com/haobinfei/ops-hub/internal/rca"
)

// playbookFromSuggestion 把 playbook 建议转成 rca.PlaybookRow。
//
// 只映射**真实存在**的字段。建议 payload 里模型可能多给字段（它爱补），
// 多给的直接忽略而不是塞进结构体 —— 塞进去会写库失败（未知列），
// 而报错说的是 SQL 层的事，跟"模型多给了个字段"看不出关系。
func playbookFromSuggestion(p model.Payload) (rca.PlaybookRow, error) {
	var row rca.PlaybookRow
	row.Name = payloadStr(p, "name")
	row.Body = payloadStr(p, "body")
	if row.Name == "" || row.Body == "" {
		return row, errors.New("手册建议缺 name 或 body")
	}
	row.MatchPattern = payloadStr(p, "match_pattern")
	row.DependsOn = payloadStr(p, "depends_on")
	if v, ok := p["priority"]; ok {
		row.Priority = payloadInt(v)
	}
	// 采纳落地一定是启用的：影子期间它没生效过，人点了采纳就是要它生效。
	// 想停用应该用页面上的「启用」开关，而不是让建议带一个 enabled=false 进来
	// （那会造出"已采纳但没生效"的状态，与"采纳成功配置没变"完全同形）。
	row.Enabled = true
	return row, nil
}

// payloadStr 取建议 payload 里的字符串字段（非字符串返回空串）。
//
// **这是全包唯一一处取 payload 字符串的地方**：model_api.go 的采纳落地与
// model_apply.go 的类型转换都调它。各写一份的话，某天一边改成"取不到时
// 返回默认值"另一边没改，同一份 payload 会在"判权"与"落地"两步得到不同的值。
func payloadStr(p model.Payload, k string) string {
	if s, ok := p[k].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// payloadInt 取整数字段（JSON 解出来是 float64）。
func payloadInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}
