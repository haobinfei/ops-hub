package core

// 模型建议域下线（ADR 0005）。
//
// 原建议类型里 rule_mapping / branch_condition 的目标表已随 ADR 0003 删除，
// 旧建议无法落地；其余类型仍按旧「故障类别」口径生成，且只能人工照做。
// 链接留着一个"按钮亮着、点了 400"的半成品状态比没有入口更糟。
//
// 下线边界：前端页面、域入口、API 封装全部删除；后端只保留 GET 只读
// （历史建议与离线评估集仍可查看，表与历史数据不删）；所有写入口统一 410，
// 文案集中在这里，后续「模型输出一条规则或一条规则级边」改造完成时
// 只需替换 server.go 里的路由映射。

import "net/http"

// modelDomainOfflineMsg 是模型建议域下线的统一说明（写入口 410 响应体）。
const modelDomainOfflineMsg = "模型建议域已下线：模型输出空间正在改造为「输出一条规则或一条规则级边」，请到规则中心人工维护；历史建议与评估集仅保留只读查看"

// handleModelDomainGone 统一承接模型建议的所有写入口，返回 410 Gone。
func (s *Server) handleModelDomainGone(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusGone, modelDomainOfflineMsg)
}
