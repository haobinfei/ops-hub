package release

// 落点 key 模板展开与 commit message 生成（PRD §2A.7 / §5.2，v0.11 一次提交两次同步）。

import (
	"fmt"
	"strings"
)

// ComponentPlaceholder 是 locked 多组件 key 模板里的占位符。
const ComponentPlaceholder = "<component>"

// ExpandKeyTemplate 把 locked 多组件 key 模板里的 <component> 换成组件 id。
// 模板里没有占位符时原样返回（单组件 / 手填完整 key 都允许）。
func ExpandKeyTemplate(tpl, component string) string {
	if tpl == "" {
		return ""
	}
	if component == "" {
		return tpl
	}
	return strings.ReplaceAll(tpl, ComponentPlaceholder, component)
}

// NeedsComponentTemplate 报告 locked 多组件时 key 模板是否必须带 <component> 占位符。
func NeedsComponentTemplate(componentCount int) bool { return componentCount > 1 }

// CommitMessage 是 v0.11 发布单唯一一次 commit 的 message（一次写两侧 key）。
// 例：release(serving): next+main 0.8.0 (R-1042)
// 单侧应用（无 next 侧，ADR 0008）只写 main key，message 用 main：
// release(authsphere): main 0.3.2 (R-1042)
func CommitMessage(appID, version, orderID string) string {
	return fmt.Sprintf("release(%s): next+main %s (%s)", appID, version, orderID)
}

// CommitMessageForSide 按是否单侧选择 message 的侧词（next+main / main）。
func CommitMessageForSide(singleSide bool, appID, version, orderID string) string {
	if singleSide {
		return fmt.Sprintf("release(%s): main %s (%s)", appID, version, orderID)
	}
	return CommitMessage(appID, version, orderID)
}

// RollbackMessage 是回滚 commit 的 message（一次恢复本单写过的 key）。
// 例：rollback(serving): next+main 0.7.0 (R-1042)
// 单侧应用：rollback(authsphere): main 0.3.2 (R-1042)
func RollbackMessage(appID, targetVersion, orderID string) string {
	return fmt.Sprintf("rollback(%s): next+main %s (%s)", appID, targetVersion, orderID)
}

// RollbackMessageForSide 按是否单侧选择回滚 message 的侧词（next+main / main）。
func RollbackMessageForSide(singleSide bool, appID, targetVersion, orderID string) string {
	if singleSide {
		return fmt.Sprintf("rollback(%s): main %s (%s)", appID, targetVersion, orderID)
	}
	return RollbackMessage(appID, targetVersion, orderID)
}

// Converged 报告 Argo CD 应用是否已收敛到目标版本（PRD §4 收敛判据）。
//   - sync.status == Synced
//   - health.status == Healthy
//   - sync.revision == 目标 chart 版本（chart 源的 revision 是 Chart.yaml version，不是 commit sha）
func Converged(syncStatus, healthStatus, revision, target string) bool {
	return syncStatus == "Synced" && healthStatus == "Healthy" && revision == target
}

// ValidVerdict 只认 PASS / FAIL / INCONCLUSIVE。
func ValidVerdict(v string) bool {
	return v == VerdictPass || v == VerdictFail || v == VerdictInconclusive
}

// CanReleaseOnVerdict 报告该判据结论是否允许放行升主侧。
// v0.12：INCONCLUSIVE 不算通过 —— 单停在 observing、可重判；只有 PASS 才能放行。
func CanReleaseOnVerdict(v string) bool { return v == VerdictPass }
