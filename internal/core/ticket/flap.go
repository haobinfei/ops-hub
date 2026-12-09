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
