package notify

// 通知分发（PRD 02 · E3）：一次故障叫几次，是可以算出来的。
//
// 三条规则决定了通知次数，而不是"有几个 app 出问题"：
//   ① 只对**根因 incident** 发通知，不按告警逐条发（逐条 = 一个 DB 故障叫 11 次）
//   ② 同一 (根因, 渠道, 接收人) 只叫一次，之后的变化折叠成"更新"
//   ③ 电话只给根因值班，不给受影响方（否则 10 个 app 就是 10 通电话）
//
// 这个包不碰数据库、不碰具体渠道：Dedup 与 Sender 都是接口，
// 好处是"10 个 app 依赖一个 DB 会叫几次"能写成测试断言，不用真发消息。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Channel 是发送渠道。电话与 IM 分开计数：电话才是真打扰。
type Channel string

const (
	ChannelIM    Channel = "im"
	ChannelPhone Channel = "phone"
)

// Kind 是消息类型。恢复通知单独去重，否则"恢复"会被当成重复的 firing 吞掉。
type Kind string

const (
	KindFiring   Kind = "firing"
	KindUpdate   Kind = "update"
	KindResolved Kind = "resolved"
)

// Recipient 是一个接收者。ID 建议用用户 id 或团队值班组 id，
// 同一人被多个团队引用时按 ID 去重 —— 算出的是"打扰了几个人"。
type Recipient struct {
	ID       string
	Team     string
	Channels []Channel
}

// Affected 是一个受影响的应用（子 incident 的锚点）。
type Affected struct {
	App  string
	Team string
}

// Event 是一次通知事件，由 incident 侧生成。
type Event struct {
	RootID   string // 根因 incident id
	RootTeam string // 根因归属团队（值班组）
	RootName string // 便于拼消息
	Kind     Kind
	Affected []Affected // 当前受影响的全部应用
	// NewlyAffected 只在 KindUpdate 时用：这次新增了谁，只通知这些团队
	NewlyAffected []Affected
	At            time.Time
}

// Message 是发给某个接收者的内容。
type Message struct {
	RootID   string
	Kind     Kind
	Title    string
	Body     string
	Channels []Channel
}

// Dedup 记录"谁已经收到过什么"。实现可以是 PG 表，也可以是内存（测试）。
type Dedup interface {
	Seen(ctx context.Context, key string) (bool, error)
	Mark(ctx context.Context, key string) error
}

// Sender 真正把消息发出去（IM webhook / 电话网关）。测试里用 recorder。
type Sender interface {
	Send(ctx context.Context, ch Channel, to Recipient, msg Message) error
}

// Result 汇总一次分发的结果，也是"会叫几次"的答案。
type Result struct {
	Sent      int
	Skipped   int
	ByChannel map[Channel]int
	ByRecip   map[string]int
}

// Dispatcher 按上面的三条规则把事件分发给接收者。
type Dispatcher struct {
	Sender Sender
	Dedup  Dedup
	// PhoneOnlyForRoot 默认 true：电话只打给根因值班组
	PhoneOnlyForRoot bool
}

// Dispatch 分发一次事件。同一事件重复调用是幂等的（靠 Dedup）。
func (d *Dispatcher) Dispatch(ctx context.Context, ev Event, recipients []Recipient) (Result, error) {
	res := Result{ByChannel: map[Channel]int{}, ByRecip: map[string]int{}}
	byTeam := map[string][]Recipient{}
	for _, r := range recipients {
		if r.ID == "" {
			continue
		}
		byTeam[r.Team] = append(byTeam[r.Team], r)
	}

	type job struct {
		rec Recipient
		ch  Channel
		msg Message
		key string
	}
	var jobs []job

	addAll := func(recs []Recipient, msg Message, forRoot bool) {
		for _, r := range recs {
			for _, ch := range effectiveChannels(r.Channels, forRoot, d.PhoneOnlyForRoot) {
				jobs = append(jobs, job{
					rec: r, ch: ch, msg: msg,
					key: dedupKey(ev, r.ID, ch),
				})
			}
		}
	}

	switch ev.Kind {
	case KindFiring:
		// ① 根因：通知根因团队（电话也打）
		addAll(byTeam[ev.RootTeam], Message{
			RootID: ev.RootID, Kind: KindFiring,
			Title: fmt.Sprintf("根因故障：%s", ev.RootName),
			Body:  firingBody(ev),
		}, true)

		// ② 每个受影响团队一条摘要，不给电话
		for _, team := range teamsOf(ev.Affected, ev.RootTeam) {
			addAll(byTeam[team], Message{
				RootID: ev.RootID, Kind: KindFiring,
				Title: fmt.Sprintf("受 %s 影响", ev.RootName),
				Body:  affectedBody(ev, team),
			}, false)
		}

	case KindUpdate:
		// 只有影响面变化才发，且只发新增受影响方的团队
		for _, team := range teamsOf(ev.NewlyAffected, ev.RootTeam) {
			addAll(byTeam[team], Message{
				RootID: ev.RootID, Kind: KindUpdate,
				Title: fmt.Sprintf("新增受影响：%s", ev.RootName),
				Body:  affectedBody(ev, team),
			}, false)
		}

	case KindResolved:
		// 恢复：发给之前被叫过的人（根因 + 受影响团队），一次收尾
		addAll(byTeam[ev.RootTeam], Message{
			RootID: ev.RootID, Kind: KindResolved,
			Title: fmt.Sprintf("已恢复：%s", ev.RootName),
			Body:  resolvedBody(ev),
		}, false)
		for _, team := range teamsOf(ev.Affected, ev.RootTeam) {
			addAll(byTeam[team], Message{
				RootID: ev.RootID, Kind: KindResolved,
				Title: fmt.Sprintf("已恢复：%s", ev.RootName),
				Body:  resolvedBody(ev),
			}, false)
		}
	}

	for _, j := range jobs {
		seen, err := d.Dedup.Seen(ctx, j.key)
		if err != nil {
			return res, err
		}
		if seen {
			res.Skipped++
			continue
		}
		if err := d.Sender.Send(ctx, j.ch, j.rec, j.msg); err != nil {
			return res, err
		}
		if err := d.Dedup.Mark(ctx, j.key); err != nil {
			return res, err
		}
		res.Sent++
		res.ByChannel[j.ch]++
		res.ByRecip[j.rec.ID]++
	}
	return res, nil
}

// effectiveChannels 落地一条规则：电话只给根因值班组。
func effectiveChannels(chs []Channel, forRoot, phoneOnlyForRoot bool) []Channel {
	if len(chs) == 0 {
		return []Channel{ChannelIM}
	}
	if !phoneOnlyForRoot || forRoot {
		return chs
	}
	out := make([]Channel, 0, len(chs))
	for _, ch := range chs {
		if ch != ChannelPhone {
			out = append(out, ch)
		}
	}
	if len(out) == 0 {
		out = []Channel{ChannelIM}
	}
	return out
}

// dedupKey 的粒度是 (根因 incident, 接收人, 渠道, 事件类型)。
// 不含受影响应用集合：影响面变化走 KindUpdate 单独去重，否则一次故障会随
// 每个新症状重复叫人。
func dedupKey(ev Event, recipientID string, ch Channel) string {
	return strings.Join([]string{ev.RootID, recipientID, string(ch), string(ev.Kind)}, "|")
}

// scopeHash 用来判断"影响面是否变化"。调用方在生成 KindUpdate 前用它比对。
func scopeHash(as []Affected) string {
	keys := make([]string, 0, len(as))
	for _, a := range as {
		keys = append(keys, a.App+"@"+a.Team)
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, ",")))
	return hex.EncodeToString(sum[:8])
}

// ScopeChanged 报告影响面是否与上次不同（相同则不必发 update）。
func ScopeChanged(prevHash string, as []Affected) bool {
	return prevHash != scopeHash(as)
}

func teamsOf(as []Affected, skip string) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range as {
		if a.Team == "" || a.Team == skip || seen[a.Team] {
			continue
		}
		seen[a.Team] = true
		out = append(out, a.Team)
	}
	sort.Strings(out)
	return out
}

func firingBody(ev Event) string {
	return fmt.Sprintf("%s 于 %s 判定为本次故障的根因；受影响 %d 个应用（%s）。",
		ev.RootName, ev.At.Format("15:04"), len(ev.Affected), appList(ev.Affected, 5))
}

func affectedBody(ev Event, team string) string {
	var mine []Affected
	for _, a := range ev.Affected {
		if a.Team == team {
			mine = append(mine, a)
		}
	}
	return fmt.Sprintf("根因是 %s（%s）。你负责的 %d 个应用受影响：%s。处置细节见根因实例，不用重复排查。",
		ev.RootName, ev.RootTeam, len(mine), appList(mine, 8))
}

func resolvedBody(ev Event) string {
	return fmt.Sprintf("%s 已恢复，受影响的 %d 个应用应随之恢复；如仍有异常，可能不是同一个根因。",
		ev.RootName, len(ev.Affected))
}

func appList(as []Affected, max int) string {
	names := make([]string, 0, len(as))
	for _, a := range as {
		names = append(names, a.App)
	}
	sort.Strings(names)
	if len(names) > max {
		return strings.Join(names[:max], "、") + fmt.Sprintf(" 等 %d 个", len(names))
	}
	if len(names) == 0 {
		return "无"
	}
	return strings.Join(names, "、")
}
