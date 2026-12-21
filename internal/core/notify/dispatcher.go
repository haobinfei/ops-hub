package notify

// 通知分发（PRD 02 · E3）。告警层没有"团队"这个概念了：
//
//   - 一线只有一个值班面（运维 oncall），所有告警都进这里；
//   - 研发不值班、不建单，只在"运维处理不了"时收到一条升级通知。
//
// 所以次数不再由受影响团队数决定，而是：
//
//	1（运维值班）+ 1（是否升级）  × 渠道  × 2（firing / resolved）
//
// 十个 app 依赖同一个 DB、每个 app 再加两条规则，这个式子仍然是 2 ——
// 这是"按 incident 聚合"而不是"按告警/按团队"发通知的全部收益。
//
// 这个包不碰数据库、不碰渠道：Dedup 与 Sender 都是接口，
// 好处是"会叫几次"能写成测试断言，不用真发消息。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Channel 是发送渠道。电话与 IM 分开计数：电话才是真打扰。
type Channel string

const (
	ChannelIM    Channel = "im"    // 飞书群机器人（也可换其它 webhook）
	ChannelEmail Channel = "email" // SMTP
	ChannelPhone Channel = "phone"
)

// Kind 是消息类型。
type Kind string

const (
	KindFiring    Kind = "firing"
	KindUpdate    Kind = "update"
	KindEscalated Kind = "escalated" // 运维处理不了，上升研发
	KindResolved  Kind = "resolved"
	// KindClaimRequest 是订阅者「申请接手」（US-302）。
	//
	// 它**反向**走：由研发发起、要叫到**一线值班**。这是唯一一条研发 → 运维的
	// 通知。没有它，「申请接手」按钮就只是个安慰剂 —— 研发以为申请了，
	// 当班运维从来没被通知过（时间线要人主动去刷才会看到）。
	KindClaimRequest Kind = "claim_request"
	// KindQualityAlert 是数据质量阈值告警（US-205）的**越界**通知。
	//
	// 为什么单独一个 kind 而不是复用 firing：它**没有 incident**。
	// firing 的语义是"某次故障实例开出来了"，去重键的第一段是实例 id；
	// 而这条说的是"整个窗口的缺失率超阈值了" —— 你没法为它建实例，
	// 也没人该去"处置"它。混用的话，去重键的 RootID 段就只能填指标名，
	// 而那会让"某个实例叫 missing_dim_rate"这种事在日志里看起来是合法的。
	KindQualityAlert Kind = "quality_alert"
	// KindQualityRecover 是对应的恢复通知。
	//
	// 为什么是真需要的一条：运维看到页面从红变绿时，无法区分
	// 「有人修了」和「平台不再判定了」（比如样本掉到门槛以下）。
	// 没有恢复通知，这两种情况在行为上一模一样 —— 而它们是相反的事实。
	//
	// 与 KindResolved 分开：resolved 说的是"这次故障实例结束了"，
	// 这条说的是"这个指标回到阈值以内了"，没有实例可言。
	KindQualityRecover Kind = "quality_recover"
	// KindAnchorUp 是锚点升级（US-103 / US-304）。
	//
	// 为什么必须单独一条而不是复用 update：锚点升级改变的是**这次故障是什么**
	// （类别从"服务 5xx"变成"DB 打满"），而不是"影响面变大了"。
	// 复用 update 的话，值班收到的卡片标题是「影响扩大」——
	// 而真正要紧的信息（根因换了、该找的人换了）一个字都没有。
	//
	// 它的正文来自 Event.Note（"由 X 升为 Y"），因为这句是判定当时算出来的，
	// 事后从 merge_decision 反推做不到（那个字段会被后续并入覆盖）。
	KindAnchorUp Kind = "anchor_up"
	// 下面三条是自愈的**终态**通知：动作没跑成 / 跑成了但没解决问题 /
	// 没解决且判断压不住（提级喊研发）。
	//
	// 为什么终态必须单独叫人、不能靠时间线事件凑：终态是**异步到达**的 ——
	// 人按下「批准」时动作才刚开始跑，几十秒到几分钟后才有结论。
	// 没有这条通知的话，那个结论只会静静写进工单时间线，
	// 而值班人早去干别的了。这正是自愈最危险的失败形态：
	// 平台以为通知到了，人以为平台会兜住。
	//
	// 为什么是**三条**而不是一条「自愈终态」带个状态字段：
	//
	//	① 收件人不同。escalated 要叫**研发**（自愈压不住了 = 该换人了），
	//	   另两条叫一线（动作没成，仍在原来的路径上处理）。
	//	   一条 kind 带状态的话，Dispatch 里就得再套一层 switch ——
	//	   而收件人写反的后果是"该来的人没收到"。
	//	② 按钮指的地方不同（工单处理记录 / 回滚说明 / 提级后的工单）。
	//	   按钮文案与实际目标不符，是"每次都有人点错、但没人报 bug"的那类问题。
	//	③ 失败**可以重批**（见 rca.ClaimRemediationApproval 允许从 failed 再批一次），
	//	   所以同一条 finding 可能失败两次。去重键靠 kind 区分不够——
	//	   这两条通知的 RootID 传的是 **finding id**（不是工单 id），
	//	   见 notify_send.go 里 notifyRemediation 的说明。
	//
	// 为什么成功（succeeded）不在这里：成功会写根因并把单置为 resolved，
	// resolved 走的是工单自己的那个通路。再发一条「自愈成功」等于同一件事
	// 说两遍 —— 而重复打扰的代价是值班开始忽略通知。
	//
	// 为什么 rejected 不在这里：拒绝是**人**刚亲手做的动作，
	// 再通知一遍等于告诉他自己刚才点了什么。
	KindRemediationFailed Kind = "remediation_failed"
	// KindRemediationRolledBack 动作生效了、指标没回来，需要按提案里的说明回滚。
	// 注意"需要回滚"≠"已回滚"：平台不会自动回滚（回滚同样会改线上系统）。
	KindRemediationRolledBack Kind = "remediation_rolled_back"
	// KindRemediationEscalated 没解决、且判断压不住，已提级并叫研发。
	KindRemediationEscalated Kind = "remediation_escalated"
	// KindClosed 是实例**收口**（ADR 0001 §4 / ADR 0002 决定三）。
	//
	// 与 KindResolved 分开的理由：resolved 说的是「现象消失」（告警都不再 firing，
	// 处置可能还在进行），closed 说的是「这次故障处理完了、可安排复盘」。
	// 语义不同（现象 vs 处置）、受众不同（还要不要管 vs 能不能复盘）；
	// 复用同一个 Kind 会让「一次故障的两个时间点共用一个去重轮次」，互相吃掉。
	KindClosed Kind = "closed"
)

// AllKinds 列出所有已定义的事件类型。
//
// 为什么要一个显式清单而不是靠反射/字符串扫描：加一个 Kind 时要动的地方
// 本来就有三处 —— Dispatch 的处理分支、飞书标题表、邮件 kicker 表。
// 有了这个清单，测试就能**逐个**验证"每个 kind 都登记过"，
// 而不是只验证"我用到的那几个"。少登记一处也不会有任何报错，
// 只会让值班收到一条标题写着 `anchor_up · xxx` 的卡片 ——
// 那种问题没人会当成 bug 报，只会当成"平台就这样"。
//
// 新增 Kind 时**必须**在这里加一行，否则 TestEveryKindHasTitle 会红。
func AllKinds() []Kind {
	return []Kind{
		KindFiring,
		KindUpdate,
		KindEscalated,
		KindResolved,
		KindClaimRequest,
		KindQualityAlert,
		KindQualityRecover,
		KindAnchorUp,
		KindRemediationFailed,
		KindRemediationRolledBack,
		KindRemediationEscalated,
		KindClosed,
	}
}

// Role 决定"这条消息发给谁"：一线值班还是研发。
type Role string

const (
	RoleOncall Role = "oncall"
	RoleDev    Role = "dev"
)

// Recipient 是一个接收者。ID 用值班组或 IM 群 id —— 不是个人，
// 因为告警层没有"谁负责这个 app"的路由概念了（app_owner 只用于展示与升级清单）。
type Recipient struct {
	ID   string
	Role Role
	// Address 是渠道地址：邮箱是电子邮箱，IM 是 webhook URL。
	// 留空表示用该渠道的默认地址（比如运维群的机器人 URL 配在环境变量里）。
	// 这样"值班组"这类抽象接收者不必在库里存地址。
	Address  string
	Channels []Channel
}

// Affected 是一个受影响的应用（子 incident 的锚点）。
type Affected struct {
	App   string
	Owner string // 研发侧看到"找谁"，但不参与路由
}

// Event 是一次通知事件，由 incident 侧生成。
type Event struct {
	RootID      string
	RootName    string
	Kind        Kind
	Severity    string // S1~S5，决定卡片/邮件的颜色
	Category    string // 故障类别
	Affected    []Affected
	NewAffected []Affected // 只在 KindUpdate 时用
	At          time.Time
	// URL 指向故障实例详情页，为空则通知里不放按钮/链接
	URL string
	// Actor 是发起这次事件的人（目前只有 KindClaimRequest 用：谁申请的接手）。
	// 消息里必须带名字，否则运维收到的是一条"有人申请接手了"——
	// 还得回页面上翻是谁，等于没通知。
	Actor string
	// Round 是本条告警的**轮次**，进去重键（目前数据质量告警与自愈终态用它）。
	//
	// 为什么需要它：有些通知没有"实例 id"这种天然的唯一身份，它们的"同一件事"
	// 不是靠实例区分的，而是靠"第几轮"。没有轮次的话只有两种结果 ——
	// 要么每轮扫描都发（轰炸），要么键固定不变、发过一次就**永远不再发**
	// （冷却期形同虚设）。Round=0 表示不带轮次，行为与旧键完全一致。
	//
	// 两个具体的用法（数值含义不同，但都满足"同一轮内稳定、跨轮必变"）：
	//
	//	数据质量告警 → 递增的轮次号（1、2、3…），同一轮重试幂等、冷却到点后必发。
	//	自愈终态     → 该终态**落库时刻的 unix 秒**。用时间戳而不是递增轮次是因为
	//	               自愈的"第几轮"要跨表算：一个人可以把同一条失败的提案
	//	               重新批准（见 rca.ClaimRemediationApproval 允许从 failed 再批），
	//	               于是同一条 finding 会失败两次。两次都该通知，而它们之间
	//	               没有任何地方记着"这是第几次"，只有时间戳是可用的身份。
	//	               同一个终态重复扫描时它不变 → 重试幂等；
	//	               第二次失败时它是新的 → 发得出去。
	Round int
	// Note 是"这次事件说明了什么变化"的一句话（KindAnchorUp 用来带
	// "由「服务」升级为「依赖」"；自愈终态三条用来带失败原因 / 验收摘要）。
	//
	// 不进 Title/Body 而是单列一个字段，是因为它**同时要进模板的两处**
	// （卡片正文 + 邮件正文），而两处模板各写一遍拼串迟早不一致。
	// 更关键的是：这句话在事件发生时才算得出来，事后重建不了 ——
	// 自愈的失败原因是那一轮 sweep 算出来的，事后再去查库已经查不到
	// "当时是因为哪一步没批才失败的"。
	Note string
}

// Message 是发给某个接收者的内容。
//
// Title / Body 是**兜底文本**：任何渠道都必须能只用这两个字段发出去。
// 其余字段是给富文本渠道（飞书卡片、HTML 邮件）用的 —— 有就渲染得更清楚，
// 没有也不影响送达。
type Message struct {
	RootID   string
	RootName string
	Kind     Kind
	Title    string
	Body     string
	Severity string // S1~S5
	Category string // 故障类别（gateway / db_conn ...）
	Affected []Affected
	NewAff   []Affected
	At       time.Time
	// URL 是指向故障实例详情页的链接；为空则卡片不带按钮。
	URL      string
	Channels []Channel
	// Actor 见 Event.Actor（谁发起的这次事件）。
	Actor string
	// Note 见 Event.Note（这次事件说明了什么变化）。
	Note string
	// Round 见 Event.Round（数据质量告警的轮次）。
	Round int
}

// Dedup 记录"谁已经收到过什么"。实现可以是 PG 表，也可以是内存（测试）。
type Dedup interface {
	Seen(ctx context.Context, key string) (bool, error)
	Mark(ctx context.Context, key string) error
}

// Sender 真正把消息发出去（IM webhook / 电话网关）。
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

// Dispatcher 按角色把事件分发给接收者。
type Dispatcher struct {
	Sender Sender
	Dedup  Dedup
	// PhoneOnlyOncall 默认 true：电话只打一线值班，研发只收 IM
	PhoneOnlyOncall bool
}

// Dispatch 分发一次事件。同一事件重复调用是幂等的（靠 Dedup）。
func (d *Dispatcher) Dispatch(ctx context.Context, ev Event, recipients []Recipient) (Result, error) {
	res := Result{ByChannel: map[Channel]int{}, ByRecip: map[string]int{}}

	role := RoleOncall
	allowPhone := true
	var title, body string
	switch ev.Kind {
	case KindFiring:
		// 根因：只通知一线值班（一条消息带全部受影响应用）
		title = fmt.Sprintf("故障：%s", ev.RootName)
		body = fmt.Sprintf("%s 于 %s 判定为根因，受影响 %d 个应用：%s。处置入口是根因实例的时间线。",
			ev.RootName, ev.At.Format("15:04"), len(ev.Affected), appList(ev.Affected, 8))
	case KindUpdate:
		// 影响面扩大：只发一线值班，不惊动研发
		title = fmt.Sprintf("影响扩大：%s", ev.RootName)
		body = fmt.Sprintf("新增受影响应用：%s（累计 %d 个）。",
			appList(ev.NewAffected, 8), len(ev.Affected))
	case KindEscalated:
		// 运维处理不了 → 研发收通知，不建单、不值班
		role, allowPhone = RoleDev, false
		title = fmt.Sprintf("研发介入：%s", ev.RootName)
		body = fmt.Sprintf("运维已确认需要研发介入（%s）。受影响应用：%s。根因与时间线在根因实例上，处置仍由运维牵头。",
			ev.RootName, ownerList(ev.Affected, 8))
	case KindResolved:
		title = fmt.Sprintf("已恢复：%s", ev.RootName)
		if len(ev.NewAffected) > 0 {
			// 父恢复、子仍在响（ADR 0001 §1.2）：正文分两批，不能说"都好了"。
			body = fmt.Sprintf("%s 已恢复，受影响的 %d 个应用中，%s 仍在告警；如仍有异常，可能不是同一个根因。",
				ev.RootName, len(ev.Affected)+len(ev.NewAffected), appList(ev.NewAffected, 8))
		} else {
			body = fmt.Sprintf("%s 已恢复，受影响的 %d 个应用应随之恢复；如仍有异常，可能不是同一个根因。",
				ev.RootName, len(ev.Affected))
		}
	case KindClosed:
		// 收口：人已经把单关了 / 拆空了，可安排复盘。
		// 只发研发（订阅者视角），不发电话 —— 这是"收工通知"，不是火警。
		role, allowPhone = RoleDev, false
		title = fmt.Sprintf("已收口：%s", ev.RootName)
		body = fmt.Sprintf("%s 已收口（工单全部关闭或已拆空），这件事可以结束了，可安排复盘。", ev.RootName)
	case KindClaimRequest:
		// 研发申请接手 → 叫当班运维。**不给电话**：这是请求，不是火警。
		// 用电话叫醒人去处理一条"我想接手"会把紧急渠道贬值 ——
		// 真正 S1 打来的那通就不那么管用了。
		allowPhone = false
		title = fmt.Sprintf("研发申请接手：%s", ev.RootName)
		body = fmt.Sprintf("%s 申请接手（%s）。申请不改状态、不停升级倒计时，是否转给他由你定。",
			actorName(ev), ev.RootName)
	case KindQualityAlert:
		// 数据质量越界：叫一线值班，**不给电话** —— 缺失率超阈值是"该安排人
		// 修标签"的信号，不是"系统在烧"。用电话叫它会把电话贬值。
		allowPhone = false
		title = fmt.Sprintf("数据质量告警：%s", ev.RootName)
		body = fmt.Sprintf("%s。这类问题不会自己好，也不会有人被在线告警叫来处理 —— 需要安排人补齐标签或调整阈值。",
			ev.RootName)
	case KindQualityRecover:
		// ⚠️ 恢复也**不给电话** —— 与告警同一条理由：电话是这套系统里
		// 最贵的渠道，被非紧急的事占用一次，真正 S1 打来的那通就少一分可信度。
		// （少了这一行，同一件事先给你一条 IM、再给你一通电话；而
		// TestQualityAlertNeverPhones 就是为它加的。）
		allowPhone = false
		title = fmt.Sprintf("数据质量恢复：%s", ev.RootName)
		body = fmt.Sprintf("%s。如仍与实际不符，可能是这一轮样本不足、根本没做判定。",
			ev.RootName)
	case KindAnchorUp:
		// 锚点升级：这次故障的**性质变了**（根因从症状层换到根因层）。
		// 只发一线值班：这是"该换个人/换个方向处理"，不是"系统在烧"，
		// 也不该在研发还没被升级叫进来之前先惊动研发。
		//
		// 不给电话的理由同数据质量告警：占用电话会让真 S1 的那通贬值。
		allowPhone = false
		title = fmt.Sprintf("锚点升级：%s", ev.RootName)
		body = fmt.Sprintf("%s 的锚点已上移：%s。依据是根因层类别到了、且同维度的下游症状在响 —— "+
			"处置方向与负责人应随之变化。", ev.RootName, ev.Note)
	case KindRemediationFailed:
		// 自愈动作没跑成（建作业失败 / 作业失败 / 超时 / 验收服务不可用）。
		//
		// 只叫一线、不给电话：这不是一次新的故障 —— 故障早就叫过了（它可能
		// 还打过电话）。这条说的是"针对那个故障做的一个动作没成"，
		// 而线上系统在 `failed` 这个分支下**什么都没变**（动作没生效）。
		// 再占用一次电话，只会把这个渠道贬值。
		allowPhone = false
		title = fmt.Sprintf("自愈未完成：%s", ev.RootName)
		body = fmt.Sprintf("%s 的自愈动作没有完成。%s 故障本身还在，而平台不会自动重试 —— "+
			"要么人工接手处理，要么重新触发分析再出一版提案（失败的提案可以重新批准）。",
			ev.RootName, ev.Note)
	case KindRemediationRolledBack:
		// 动作执行了、指标没回来。这条比 failed 严重一档的原因很具体：
		// failed 是"什么都没变"，这里是"**线上被动过了**，而且没变好"。
		// 所以正文必须说清两件事：动作已经生效、以及回滚**不会**自动发生。
		//
		// 权责同上：只叫一线、不给电话。动作已经结束了，没有正在恶化的东西
		// 需要立刻打断一个人。
		allowPhone = false
		title = fmt.Sprintf("需要回滚：%s", ev.RootName)
		body = fmt.Sprintf("%s 的自愈动作已执行，但验收判定**没有恢复**：%s。\n"+
			"⚠️ 平台不会自动回滚 —— 回滚同样会改线上系统，需要另行审批。"+
			"请按工单里的回滚说明人工处理，或重新触发分析。",
			ev.RootName, ev.Note)
	case KindRemediationEscalated:
		// 没恢复、且判断压不住 → 提级到 S1 并叫研发介入。
		//
		// role 是**研发**（与 KindEscalated 同一条理由）：自愈这条路已经走到头了，
		// 剩下的是"这个故障本身的机制问题"，正是研发该看的。叫给一线等于
		// 把一封已经说过"我处理不了"的信寄回给寄信人。
		//
		// allowPhone=false：研发本来就不打电话（且 PhoneOnlyOncall 也会挡），
		// 但写出来是为了和 KindEscalated 保持同一形状 —— 少一行的话，
		// 将来有人改 PhoneOnlyOncall 的默认值，这条会静默地开始打给研发。
		role, allowPhone = RoleDev, false
		title = fmt.Sprintf("自愈失败·已提级：%s", ev.RootName)
		body = fmt.Sprintf("%s 的自愈未解决问题，已提级为 S1 并通知研发：%s。\n"+
			"处置仍由运维牵头，研发介入分析根因；相关动作与验收证据在工单上。",
			ev.RootName, ev.Note)
	default:
		return res, fmt.Errorf("未知事件类型 %q", ev.Kind)
	}

	for _, r := range recipients {
		if r.ID == "" || r.Role != role {
			continue
		}
		for _, ch := range effectiveChannels(r.Channels, allowPhone, d.PhoneOnlyOncall) {
			key := dedupKey(ev, r.ID, ch)
			seen, err := d.Dedup.Seen(ctx, key)
			if err != nil {
				return res, err
			}
			if seen {
				res.Skipped++
				continue
			}
			if err := d.Sender.Send(ctx, ch, r, Message{
				RootID: ev.RootID, RootName: ev.RootName, Kind: ev.Kind,
				Title: title, Body: body, Channels: r.Channels,
				Severity: ev.Severity, Category: ev.Category,
				Affected: ev.Affected, NewAff: ev.NewAffected,
				At: ev.At, URL: ev.URL, Actor: ev.Actor, Round: ev.Round,
				Note: ev.Note,
			}); err != nil {
				return res, err
			}
			if err := d.Dedup.Mark(ctx, key); err != nil {
				return res, err
			}
			res.Sent++
			res.ByChannel[ch]++
			res.ByRecip[r.ID]++
		}
	}
	return res, nil
}

// effectiveChannels 落地一条规则：电话只打一线值班，研发只收 IM。
func effectiveChannels(chs []Channel, allowPhone, phoneOnlyOncall bool) []Channel {
	if len(chs) == 0 {
		return []Channel{ChannelIM}
	}
	if allowPhone || !phoneOnlyOncall {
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

// dedupKey 的粒度是 (根因, 接收者, 渠道, 事件类型)，按需再带上"是谁 / 第几轮"。
// 不含受影响应用集合：影响面变化走 KindUpdate 单独去重，否则一次故障会随
// 每个新症状重复叫人。
//
// Actor 只在非空时进键（目前只有 claim_request 会带）：不带的话，
// 张三申请接手之后李四再申请，第二次会被判成"同一条"而**静默丢掉** ——
// 运维只看到一个人申请过。同一个人的重复申请仍然被幂等挡住。
//
// Round 只在 > 0 时进键（数据质量告警的自愈终态会带）：
//   - 不带：冷却期到点后的再提醒键不变，会被当成"发过了"而永久丢弃，
//     表现是"再也没响过"；
//   - 恒定带：第一轮的键变成 `...|0`，与升级前的历史记录对不上，
//     升级后同一条告警会重发一次。
//
// **Round 是"同一轮内重试幂等"与"跨轮必发"之间唯一的旋钮**，别顺手去掉。
func dedupKey(ev Event, recipientID string, ch Channel) string {
	parts := []string{ev.RootID, recipientID, string(ch), string(ev.Kind)}
	if ev.Actor != "" {
		parts = append(parts, ev.Actor)
	}
	if ev.Round > 0 {
		parts = append(parts, strconv.Itoa(ev.Round))
	}
	return strings.Join(parts, "|")
}

// Policy 是一个严重级别的升级策略（来自 core_escalation_policy，页面可配）。
type Policy struct {
	Severity string
	// After 是"多久没确认就升级"。0 表示不升级（只进运维群）。
	After    time.Duration
	Channels []Channel
}

// DefaultEscalationAfter 是查不到配置时的兜底：15 分钟。
const DefaultEscalationAfter = 15 * time.Minute

// Due 判断该不该升级。ackAt 非零表示一线已确认在看（不升级）；
// After=0 表示这个级别不升级。
func (p Policy) Due(openedAt, ackAt, now time.Time) bool {
	if p.After <= 0 || openedAt.IsZero() {
		return false
	}
	if !ackAt.IsZero() {
		return false
	}
	return !now.Before(openedAt.Add(p.After))
}

// ChannelsOrDefault 返回升级时要用的渠道：配置空则只发 IM。
func (p Policy) ChannelsOrDefault() []Channel {
	if len(p.Channels) == 0 {
		return []Channel{ChannelIM}
	}
	return p.Channels
}

// PolicySet 是「严重级别 → 策略」的集合。
type PolicySet map[string]Policy

// DefaultPolicies 与 PRD 05 §六.1 的建议值一致：S1 5 分钟（IM+电话）、
// S2 15 分钟（IM）、S3 不升级。种子数据在 0037 迁移里，这里只是进程内兜底。
func DefaultPolicies() PolicySet {
	return PolicySet{
		"S1": {Severity: "S1", After: 5 * time.Minute, Channels: []Channel{ChannelIM, ChannelPhone}},
		"S2": {Severity: "S2", After: DefaultEscalationAfter, Channels: []Channel{ChannelIM}},
		"S3": {Severity: "S3", After: 0, Channels: []Channel{ChannelIM}},
	}
}

// For 取某个级别的策略；未知级别按 S2 的兜底（15 分钟、只发 IM）。
func (s PolicySet) For(severity string) Policy {
	if p, ok := s[severity]; ok {
		return p
	}
	return Policy{Severity: severity, After: DefaultEscalationAfter, Channels: []Channel{ChannelIM}}
}

// scopeHash 用来判断"影响面是否变化"。调用方生成 KindUpdate 前用它比对。
func scopeHash(as []Affected) string {
	keys := make([]string, 0, len(as))
	for _, a := range as {
		keys = append(keys, a.App)
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, ",")))
	return hex.EncodeToString(sum[:8])
}

// ScopeChanged 报告影响面是否与上次不同（相同则不必发 update）。
func ScopeChanged(prevHash string, as []Affected) bool {
	return prevHash != scopeHash(as)
}

// actorName 是「谁发起了这件事」在消息里的说法。
//
// 名字为空时**必须给一个明确的说法**（"有人"），不能拼出「申请接手：xxx」——
// 那读起来像"xxx 这个应用申请了接手"。运维收到一条主体不明的通知，
// 下一步就是回页面上翻，等于这次通知没起作用。
func actorName(ev Event) string {
	if n := strings.TrimSpace(ev.Actor); n != "" {
		return n
	}
	return "有人"
}

func appList(as []Affected, max int) string {
	names := make([]string, 0, len(as))
	for _, a := range as {
		names = append(names, a.App)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "无"
	}
	if len(names) > max {
		return strings.Join(names[:max], "、") + fmt.Sprintf(" 等 %d 个", len(names))
	}
	return strings.Join(names, "、")
}

// ownerList 给研发看的清单：应用名（负责人），去重后按名字排序。
func ownerList(as []Affected, max int) string {
	seen := map[string]bool{}
	var out []string
	for _, a := range as {
		s := a.App
		if a.Owner != "" {
			s += "（" + a.Owner + "）"
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return "无"
	}
	if len(out) > max {
		return strings.Join(out[:max], "、") + fmt.Sprintf(" 等 %d 个", len(out))
	}
	return strings.Join(out, "、")
}
