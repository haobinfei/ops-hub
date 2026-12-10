package ticket

// 抖动冷却（PRD 02 · E2 / US-203）。
//
// 一条告警 resolved 之后 15 分钟内又 firing，多半是探针抖动而不是新故障：
// 重开工单会让值班每几分钟看到一条"新"故障，反而淹没真问题。
// 所以冷却期内只更新计数与时间线，不改状态。
//
// 注意边界：冷却**只对同一 fingerprint 生效**。同一个 incident 下的**新告警**
// 不受限制 —— 那是新增证据，该进时间线。

import "time"

// FlapCooldown 是抖动冷却期。2026-12-09 拍板 15 分钟：
// 探针抖动周期通常 1~3 分钟，5 分钟盖不住；1 小时又会把真复发当抖动。
const FlapCooldown = 15 * time.Minute

// WithinFlapCooldown 判断同一告警是否仍在冷却期内。
func WithinFlapCooldown(resolvedAt, now time.Time) bool {
	if resolvedAt.IsZero() || now.Before(resolvedAt) {
		return false
	}
	return now.Sub(resolvedAt) < FlapCooldown
}

// FlappingThreshold 是一小时内复发多少次就标记为抖动。
//
// 只压制不标记，等于把噪音藏起来：值班不知道"这条一直在抖"，也就没人去调阈值。
const FlappingThreshold = 3

// ShouldMarkFlapping 判断是否该给这条告警打 flapping 标记。
func ShouldMarkFlapping(recurrencesLastHour int) bool {
	return recurrencesLastHour >= FlappingThreshold
}

// FlapAction 是「已解决的单又被同一告警触发」时的处置动作。
type FlapAction int

const (
	// FlapReopen 过了冷却期，按真复发处理：重开单子。
	FlapReopen FlapAction = iota
	// FlapSuppress 冷却期内，判为抖动：不重开，只累加 flap_count。
	FlapSuppress
)

// FlapActionFor 决定该重开还是该压制。抽成纯函数是为了让"接不接线"这件事
// 有测试钉住 —— 2026-12-09 之前纯函数都写好了却没被 Ingest 调用，
// 15 分钟冷却形同虚设（重开分支无条件重开）。测试在 flap_test.go。
func FlapActionFor(resolvedAt *time.Time, at time.Time) FlapAction {
	if resolvedAt == nil || !WithinFlapCooldown(*resolvedAt, at) {
		return FlapReopen
	}
	return FlapSuppress
}

// FlapNote 是「这次压制要不要往时间线写一条」的结论（US-204）。
//
// 为什么要专门做一个判据：改造前**每一次**被压制的触发都写一条评论，
// 一条每 3 分钟抖一次的告警一晚上能刷出几百条 —— 时间线被淹没，
// 真问题（谁在什么时候动过这张单）反而看不见。
//
// 但又不能干脆不写：US-203 已经定下「只压制不标记等于把噪音藏起来」。
// 所以取中间：**只在状态发生变化时写一条**，次数交给 flap_count 累加。
type FlapNote int

const (
	// FlapNoteSilent 不写：计数在涨，但时间线上"这件事"没有新信息。
	FlapNoteSilent FlapNote = iota
	// FlapNoteFirst 第一次压制：必须写。否则值班会看到"单子被解决了"之后
	// 时间线一片空白，而实际上同一告警一直在响 —— 那才是真的藏噪音。
	FlapNoteFirst
	// FlapNoteFlapping 刚跨过抖动阈值：必须写。这是"该去调阈值或加 for"的
	// 唯一提示，漏掉它就没人会去治理。
	FlapNoteFlapping
)

// ShouldNoteFlap 决定这次压制要不要留痕。prevCount/prevFlapping 是**压制前**
// 的值（由 SQL 的 UPDATE ... RETURNING 拿到旧值），nowFlapping 是本次算出的新值。
//
// 两个"写"的时机都对应状态变化；其余情况只累加计数。
// 注意 prevCount==0 与"刚变 flapping"可能同一次发生，此时 First 优先 ——
// 它信息更基础（"开始被压了"），而 flapping 那条会在下一轮补上。
func ShouldNoteFlap(prevCount int, prevFlapping, nowFlapping bool) FlapNote {
	if prevCount == 0 {
		return FlapNoteFirst
	}
	if nowFlapping && !prevFlapping {
		return FlapNoteFlapping
	}
	return FlapNoteSilent
}
