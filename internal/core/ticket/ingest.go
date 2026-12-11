package ticket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// AlertEvent 是 alertengine 投过来的一次评估结果。
type AlertEvent struct {
	Fingerprint string
	RuleName    string // 人读的名字
	RuleID      string // 规则标识
	TeamName    string // 团队名，必须已存在
	Status      string // firing | resolved
	Severity    string
	Title       string
	Description string
	Target      string
	Value       float64
	Labels      map[string]string
	At          time.Time
	// RuleFor / RuleNote 给根因分析用：反推症状起点要知道规则持续了多久，
	// 模型判断「是不是误报」要看规则原文说明。
	RuleFor  time.Duration
	RuleNote string
}

// classify 用故障树给规则名分类。没有注入分类器时返回空串。
func (s *Store) classify(ctx context.Context, ruleName string) string {
	if s.faultTree == nil {
		return ""
	}
	return s.faultTree.Classify(ctx, ruleName)
}

// appOf 从样本标签里取 catalog 身份。
//
// 标签名有两套写法：KSM 导出后是 label_platform_io_app_id，
// 有些应用指标自己带 app_id。都认，取到第一个非空的。
func appOf(labels map[string]string) (appID, service, owner, tier string) {
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v := labels[k]; v != "" {
				return v
			}
		}
		return ""
	}
	return pick("label_platform_io_app_id", "platform_io_app_id", "app_id"),
		pick("label_platform_io_service", "platform_io_service", "app_service"),
		pick("label_platform_io_owner", "platform_io_owner", "app_owner"),
		pick("label_platform_io_tier", "platform_io_tier", "app_tier")
}

// Ingest 把告警落成工单。
//
// **状态由人决定，告警只记事实**：
//   - 触发：没有未关闭的单就建；已解决的单（resolved）自动重开为 open 并记一笔 reopen；
//     正在处理的单只更新触发值与标签，不刷事件（否则每 30 秒一条）。
//   - 恢复：只在工单上加一条评论「告警已恢复，待确认」，**不改状态**。
//   - 分诊：规则标成 evidence 的告警不建单，挂到宿主单（找不到宿主就建孤儿单）；
//     上游抑制边成立时同理。这一层决定工单量，和 portal 语义一致。
//
// 并单靠唯一索引（status <> 'closed' + fingerprint）保证并发下只有一张。
func (s *Store) Ingest(ctx context.Context, ev AlertEvent) (string, bool, error) {
	labels, err := json.Marshal(ev.Labels)
	if err != nil {
		return "", false, err
	}
	appID, appService, appOwner, appTier := appOf(ev.Labels)

	// 事件流先记，失败不阻断建单 —— 事件是证据，工单是动作
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO core_alert_events (fingerprint, rule_name, rule_id, team_name, status, value, target, labels, at,
			app_id, app_service, app_owner, app_tier)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		ev.Fingerprint, ev.RuleName, ev.RuleID, ev.TeamName, ev.Status, ev.Value, ev.Target, labels, ev.At,
		appID, appService, appOwner, appTier)

	if ev.Status == "resolved" {
		// 恢复照走：静默前建的单也要被标 resolved，否则会留一张永远在响的单。
		return "", false, s.onResolved(ctx, ev)
	}

	// 静默检查放在建单前、事件记录后：
	// 命中静默 → 事件已记（core_alert_events，证据不丢），但不建单。
	if s.silences != nil {
		if hit, reason := s.silences.Match(ctx, ev.RuleName, ev.TeamName, ev.Labels); hit {
			return "", false, s.noteSilenced(ctx, ev, reason)
		}
	}

	dec := s.route(ctx, ev)
	// 平台建议的严重度（重启分档，US-501）**在这里一次性套用**，
	// 而不是在各自的 INSERT 里再加一次判断：同一张单会出现在三处
	// （incident 通知的 severity、core_tickets.severity、core_ticket_alerts.severity），
	// 漏掉任何一处就会出现"单子是 S1、通知说 S2"。
	//
	// 只在平台**升**严重度时覆盖：分档说 S1 而规则写的是 S1 时值相同；
	// 若规则写了更严重的级别（如 S1）、分档说按原级别，也不能把 S1 降下来。
	if dec.severity != "" && severityRank(dec.severity) < severityRank(ev.Severity) {
		ev.Severity = dec.severity
	}
	if dec.tierWhy != "" {
		logx.Info("重启类告警按平台分档", "rule", ev.RuleName, "fingerprint", ev.Fingerprint,
			"notify", string(dec.notify), "severity", ev.Severity, "why", dec.tierWhy)
	}
	var incID string
	var incCreated bool
	var incResolved IncidentResolved
	if s.incidents != nil && !dec.notify.IsEvidence() {
		// 方案 B：先定"属于哪次故障"，再建单 —— 顺序反过来的话，
		// 建单已提交、归属失败，就会留下没有 incident 的单。
		res, err := s.incidents.Resolve(ctx, IncidentAlert{
			Class:       dec.class,
			Dims:        dimsOf(ev),
			Scope:       scopeOf(ev),
			Dep:         depOf(ev),
			Rule:        ev.RuleName,
			At:          ev.At,
			Team:        ev.TeamName,
			Labels:      ev.Labels,
			Fingerprint: ev.Fingerprint,
			// US-503：事件型告警在合并侧用更短的时间窗。判据在 faulttree
			// 一处实现（与分档同源），这里只把结论传下去。
			Event: faulttree.IsEventRule(ev.RuleName),
		})
		if err != nil {
			// 归属失败不能阻断建单：宁可这张单暂时没 incident，
			// 也不能因为合并层出问题让故障单丢失。人工可在页面上补挂。
			logx.Error("incident 归属失败，按无归属建单", "err", err,
				"rule", ev.RuleName, "fingerprint", ev.Fingerprint)
		} else {
			incResolved = res
			incID, incCreated = res.ID, res.Created
		}
	}
	if incID != "" && s.incidentHook != nil {
		// 回调里的错误不影响建单（钩子自己负责记录）——顺序放在建单之前：
		// 通知说的是"这个实例开张了"，而不是"这张单建好了"。
		s.incidentHook(ctx, IncidentEvent{
			IncidentID: incID, Created: incCreated, Class: dec.class,
			Title: ev.Title, Severity: ev.Severity,
			IsResource: incResolved.IsResource,
			ParentIDs:  incResolved.ParentIDs,
			ChildIDs:   incResolved.ChildIDs,
			AnchorUp:   incResolved.AnchorUp,
			AnchorFrom: incResolved.AnchorFrom,
			AnchorTo:   incResolved.AnchorTo,
		})
	}
	return s.onFiring(ctx, ev, labels, appID, appService, appOwner, appTier, dec, incID, incCreated)
}

// dimsOf 从告警标签里取合并维度。只取引擎认识的那几个键：
// cluster / node / service / namespace（pod、instance 是易变维度，不参与合并）。
func dimsOf(ev AlertEvent) map[string]string {
	out := map[string]string{}
	for _, k := range []string{"cluster", "node", "service", "namespace"} {
		if v := strings.TrimSpace(ev.Labels[k]); v != "" {
			out[k] = v
		}
	}
	// service 兜底：有些规则只带 app_service，没有 service 标签
	if out["service"] == "" {
		if v, _, _, _ := appOf(ev.Labels); v != "" {
			out["service"] = v
		}
	}
	return out
}

// depOf 判断这条告警指向的是不是"集群外共享资源"。
//
// 优先用中间件标识标签（采集侧会打 middleware_kind / middleware）；
// 没有标签时按规则名兜底粗判。它只决定"要不要用 dep 键"，
// 至于"这个资源是否真的服务了对方"，由合并侧的依赖证据门（core_app_dependencies）
// 校验 —— 两层分工：这里定身份，那里验关系。
func depOf(ev AlertEvent) (dep string) {
	kind := strings.TrimSpace(ev.Labels["middleware_kind"])
	if kind == "" {
		switch {
		case strings.Contains(ev.RuleName, "PostgreSQL"), strings.Contains(ev.RuleName, "PG"),
			strings.Contains(ev.RuleName, "数据库连接"), strings.Contains(ev.RuleName, "连接打满"):
			kind = "postgresql"
		case strings.Contains(ev.RuleName, "Redis"):
			kind = "redis"
		}
	}
	if kind == "" {
		return ""
	}
	id := firstNonEmpty(ev.Labels["middleware"], ev.Labels["instance"], ev.Target)
	if id == "" {
		return ""
	}
	return kind + ":" + id
}

// scopeOf 返回资源作用域。scope=global 表示集群外共享资源（允许跨集群合并），
// 其余按 cluster:<name>（cluster 缺失即空串，引擎会拒绝合并 —— 这是有意的，
// 集群内资源缺 cluster 属数据质量问题，不该猜）。
func scopeOf(ev AlertEvent) string {
	if depOf(ev) != "" && strings.TrimSpace(ev.Labels["cluster"]) == "" {
		return "global"
	}
	if c := strings.TrimSpace(ev.Labels["cluster"]); c != "" {
		return "cluster:" + c
	}
	return ""
}

// routeDecision 建单前对这条规则的分诊结论。
type routeDecision struct {
	class    string
	notify   faulttree.Notify
	declared bool // 规则是否在 fault_rule_map 里显式配过
	// severity 是**平台建议覆盖**的严重度（US-501 重启分档）。
	// 空 = 用告警自己的严重度。有值时必须覆盖到建单/通知/关联告警三处，
	// 否则会出现"单子是 S2、通知说 S1"这种自相矛盾。
	severity string
	// tierWhy 是分档理由，写进时间线：值班在页面上要能看到
	// "为什么这次是 evidence、为什么这次直接 S1"，而不是只能猜。
	tierWhy string
}

// route 查规则的分诊级别。未配过的规则按 ticket 处理——行为与改造前一致，
// 漏配不会丢告警。
//
// 重启类自动分档（US-501 / PRD 05 §六.3）在**规则没显式配 evidence 时**生效：
//
//	规则配了 evidence → 尊重规则（作者最清楚这条规则是不是纯证据）
//	其余            → 平台按「同一实例窗口内的重启次数」分档
//
// 为什么这样切：PRD 拍板的是"平台分档为主、规则 notify 作为显式覆盖"。
// 但 `fault_rule_map.notify` 是 NOT NULL DEFAULT 'ticket'，**没法区分**
// "作者显式填了 ticket"和"作者没填、取默认" —— 拿 `declared` 判会变成
// "所有已配规则都不分档"，分档等于没接线。所以只在 evidence 这一个方向上
// 让规则覆盖（那是有确切语义的、且作者一定有意的），ticket 默认交给平台。
func (s *Store) route(ctx context.Context, ev AlertEvent) routeDecision {
	if s.faultTree == nil {
		return routeDecision{notify: faulttree.NotifyTicket}
	}
	class, notify, declared := s.faultTree.Route(ctx, ev.RuleName)
	if !notify.Valid() {
		notify = faulttree.NotifyTicket
	}
	dec := routeDecision{class: class, notify: notify, declared: declared}
	if notify.IsEvidence() {
		// 规则显式判为证据：这就是作者的意图，不做平台分档
		return dec
	}
	if !faulttree.IsRestartRule(ev.RuleName) {
		return dec
	}
	return s.applyRestartTier(ctx, ev, dec)
}

// applyRestartTier 按窗口内的重启次数给重启类告警分档（US-204 / US-501）。
//
// 统计口径：从 core_alert_events 数同一 fingerprint 在 EventWindow 内的
// firing 条数。**不新增计数列** —— 引擎是边沿触发的（每条 firing 对应一次
// 真实的"起来了"，见 firingCountLastHour 的注释），事件表本来就是这件事的
// 唯一事实来源。另存一列等于把同一件事实存两份，迟早对不上。
//
// 事件读失败时不改分档（保持规则原级别）：分档是**增益**，
// 为了它把一条正常告警降级或吞掉，代价远大于收益。
func (s *Store) applyRestartTier(ctx context.Context, ev AlertEvent, dec routeDecision) routeDecision {
	st, err := s.restartEventsSince(ctx, ev.Fingerprint)
	if err != nil {
		logx.Error("重启分档统计失败，按规则原级别处理", "err", err,
			"rule", ev.RuleName, "fingerprint", ev.Fingerprint)
		return dec
	}
	d := faulttree.RestartNotify(st.Count, st.OOMStreak())
	dec.notify = d.Notify
	dec.severity = d.Severity
	// 理由带上实际数出来的次数：只写"反复重启"等于没给依据，
	// 值班看到 evidence 会以为是漏配。
	dec.tierWhy = fmt.Sprintf("%s（%d 分钟内 %d 次触发）",
		d.Reason, int(faulttree.EventWindow.Minutes()), st.Count)
	return dec
}

// firingCountLastHour 数同一告警近一小时内"从未响到响"的次数，用于判定 flapping。
//
// 为什么能直接数事件表：告警引擎是**边沿触发**的（`state.go` 的 forLua 只在
// 状态转换时返回 Fired/Recovered），所以 core_alert_events 里每一条 firing
// 就对应一次真实的"起来了"，而不是每轮评估都记一条。这一点如果变了
// （改成每轮都写），这个计数会虚高，flapping 会误判 —— 所以写在这里备查。
func firingCountLastHour(ctx context.Context, tx pgx.Tx, fingerprint string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `
		SELECT count(*)::int FROM core_alert_events
		WHERE fingerprint = $1 AND status = 'firing'
		  AND at > now() - interval '1 hour'`, fingerprint).Scan(&n)
	return n, err
}

// openTicketOf 取该 fingerprint 下唯一一张未关闭的工单（加行锁）。
//
// resolvedAt 一并取出：抖动冷却要靠它判断"这张单刚被解决多久"（见 onFiring）。
// 表上它是可空列，所以走 *time.Time —— 但这里不会为 NULL（status<>'closed'
// 且历史单此刻必有 resolved_at 的行才需要它）。
func openTicketOf(ctx context.Context, tx pgx.Tx, fingerprint string) (id, status string, resolvedAt *time.Time, err error) {
	err = tx.QueryRow(ctx, `
		SELECT id::text, status, resolved_at FROM core_tickets
			WHERE alert_fingerprint = $1 AND status <> 'closed'
			FOR UPDATE`, fingerprint).Scan(&id, &status, &resolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil, nil
	}
	return id, status, resolvedAt, err
}

func (s *Store) onFiring(ctx context.Context, ev AlertEvent, labels []byte,
	appID, appService, appOwner, appTier string, dec routeDecision,
	incidentID string, incidentCreated bool) (string, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// ① 分诊为证据：不建新单。先找宿主（上游根因所在的单），
	//    找不到就建一张孤儿单——它可能是某个还没建单的故障的第一条线索，
	//    丢了就永远看不到。
	if dec.notify.IsEvidence() {
		causes := []string{}
		if s.faultTree != nil {
			causes = s.faultTree.CauseOf(ctx, dec.class)
		}
		host, err := s.findHost(ctx, tx, ev, causes, "")
		if err != nil {
			return "", false, err
		}
		if host != "" {
			if err := s.attachEvidence(ctx, tx, host, ev, dec.class, appID, appService, labels,
				evidenceWhy(dec, "证据告警并入（分诊为 evidence）")); err != nil {
				return "", false, err
			}
			if err := tx.Commit(ctx); err != nil {
				return "", false, err
			}
			return host, false, nil
		}
		return s.createEvidenceOrphan(ctx, tx, ev, labels, dec, appID, appService, appOwner, appTier)
	}

	// ② 抑制检查：上游顶事件已经成立时，下游降级为证据，不建新单。
	//    必须在普通建单之前——把一条本该被吸收的告警建成新单，会让值班人
	//    以为又多了一个独立故障。
	if s.faultTree != nil {
		for _, e := range s.faultTree.Suppressors(ctx, dec.class) {
			// 空 equal 不参与抑制（失败即不抑制）。portal 的教训：没有维度
			// 约束时，一台机器挂掉会把全站的下游告警全部抑制掉。
			if strings.TrimSpace(e.Equal) == "" {
				continue
			}
			host, err := s.findHost(ctx, tx, ev, []string{e.From}, e.Equal)
			if err != nil {
				return "", false, err
			}
			if host == "" {
				continue
			}
			if err := s.attachEvidence(ctx, tx, host, ev, dec.class, appID, appService, labels,
				"被上游抑制（"+e.From+" → "+e.To+"）"); err != nil {
				return "", false, err
			}
			if err := tx.Commit(ctx); err != nil {
				return "", false, err
			}
			return host, false, nil
		}
	}

	id, status, resolvedAt, err := openTicketOf(ctx, tx, ev.Fingerprint)
	if err != nil {
		return "", false, err
	}

	if id == "" {
		var newID string
		err = tx.QueryRow(ctx, `
			INSERT INTO core_tickets (id, code, title, description, status, severity, source,
				team_name, creator_name, alert_fingerprint, alert_labels, alert_value, rule_name, rule_id,
				app_id, app_service, app_owner, app_tier, fault_class, needs_eval, needs_eval_at, incident_id)
			VALUES (gen_random_uuid(),
			        'INC-' || to_char(now(), 'YYYYMMDD') || '-' || lpad(nextval('core_ticket_code_seq')::text, 3, '0'),
			        $1, $2, 'open', $3, 'alert', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, true, now(), $16)
			RETURNING id::text`,
			ev.Title, ev.Description, ev.Severity, ev.TeamName, "告警系统",
			ev.Fingerprint, labels, ev.Value, ev.RuleName, ev.RuleID, appID, appService, appOwner, appTier,
			dec.class, nullableUUID(incidentID)).Scan(&newID)
		if err != nil {
			return "", false, fmt.Errorf("建单失败: %w", err)
		}
		if err := addEvent(ctx, tx, newID, "create", "", "告警系统", "", "", "open"); err != nil {
			return "", false, err
		}
		if _, err := s.linkAlert(ctx, tx, newID, ev, appID, appService, s.classify(ctx, ev.RuleName), ""); err != nil {
			return "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return newID, true, nil
	}

	if status == "resolved" {
		// 抖动冷却（US-203）：单刚被解决，同一告警又在响，多半是探针抖动而非新故障。
		// 冷却期内**不重开**，只累加复发计数 —— 否则值班每隔几分钟就看到一条"新"故障，
		// 真问题反而被淹没。冷却只对同一 fingerprint 生效（本分支天然如此）；
		// 同一 incident 下的**新告警**不受影响，那是新增证据，照常进时间线。
		//
		// 判据用单的 resolved_at 而不是"上次 resolved 事件"：前者是状态的一部分，
		// 事务内加行锁读出来不会有竞态。
		if FlapActionFor(resolvedAt, ev.At) == FlapSuppress {
			n, err := firingCountLastHour(ctx, tx, ev.Fingerprint)
			if err != nil {
				return "", false, err
			}
			flapping := ShouldMarkFlapping(n)
			// 只压制不标记等于把噪音藏起来：flap_count 与 flapping 让值班看到
			// "这条一直在抖"，才有依据去调阈值或给规则加 for。
			//
			// RETURNING 旧值是为了让"要不要写时间线"由**同一条语句**看到的状态决定：
			// 先 SELECT 再 UPDATE 的话，两个 worker 同时判就会各自读到同样的旧值、
			// 同时决定写，于是又变成两条。留痕次数在并发下也必须确定。
			var prevCount int
			var prevFlapping bool
			if err := tx.QueryRow(ctx, `
				UPDATE core_tickets
				SET flap_count = flap_count + 1, flapping = $2, updated_at = now(),
				    alert_value = $3, alert_labels = $4,
				    incident_id = COALESCE(incident_id, $5::uuid)
				WHERE id = $1
				RETURNING flap_count - 1, COALESCE(flapping, false)`,
				id, flapping, ev.Value, labels, nullableUUID(incidentID)).
				Scan(&prevCount, &prevFlapping); err != nil {
				return "", false, err
			}
			// 时间线降噪（US-204）：只在状态变化时写一条（第一次压制 / 刚判为抖动），
			// 其余只累加计数。改造前每次压制都写，一条抖动告警一晚上能刷几百条，
			// 把"谁什么时候动过这张单"淹掉；而完全不写又会把噪音藏起来（US-203）。
			if ShouldNoteFlap(prevCount, prevFlapping, flapping) != FlapNoteSilent {
				// 「已压下 N 次」用 flap_count（本单累计），**不是**上一条语句里的 n
				// （近一小时触发次数）。两个数都叫"次数"，改造前这句话用的是 n，
				// 与页面上读 flap_count 显示的那句对不上 —— 同一句话两个数字，
				// 值班会以为其中一处坏了。统一到 flap_count。
				body := fmt.Sprintf("冷却期内再次触发（%d 分钟内），未重开；已压下 %d 次。",
					int(FlapCooldown.Minutes()), prevCount+1)
				if flapping && !prevFlapping {
					body += " 该告警一小时内已反复抖动 3 次以上，建议调整规则阈值或补 for 抑制。"
				}
				if err := addEvent(ctx, tx, id, "comment", "", "告警系统", body, "resolved", "resolved"); err != nil {
					return "", false, err
				}
			}
		} else {
			// 人工已解决的单又被触发（且已过冷却）→ 重开，但记一笔，让人知道是「复发」。
			// 同时清掉 flapping：这已是一次真复发、进入正常处理，不该还挂着"抖动中"
			// 的标签（flap_count 保留，抖动历史仍可查）。
			if _, err := tx.Exec(ctx, `
				UPDATE core_tickets
				SET status = 'open', resolved_at = NULL, updated_at = now(),
				    flapping = false,
				    alert_value = $2, alert_labels = $3,
				    incident_id = COALESCE(incident_id, $4::uuid)
				WHERE id = $1`, id, ev.Value, labels, nullableUUID(incidentID)); err != nil {
				return "", false, err
			}
			if err := addEvent(ctx, tx, id, "reopen", "", "告警系统",
				"同一告警再次触发，自动重开（原处理过程保留在下方）", "resolved", "open"); err != nil {
				return "", false, err
			}
		}
	} else {
		// 还在处理中：只更新证据，不刷事件
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets SET updated_at = now(), alert_value = $2, alert_labels = $3,
			    incident_id = COALESCE(incident_id, $4::uuid)
			WHERE id = $1`, id, ev.Value, labels, nullableUUID(incidentID)); err != nil {
			return "", false, err
		}
	}
	inserted, err := s.linkAlert(ctx, tx, id, ev, appID, appService, s.classify(ctx, ev.RuleName), "")
	if err != nil {
		return "", false, err
	}
	// 新规则进单才重算类别：同类续报每次都重算会让类别来回漂，
	// 值班人会以为故障性质变了。
	if inserted {
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets SET fault_class = '', needs_eval = true, needs_eval_at = now()
			WHERE id = $1`, id); err != nil {
			return "", false, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return id, false, nil
}

// findHost 找「这条证据该挂到哪张单」。
//
// fromClasses 是上游根因类别；equal 是抑制边的维度约束（逗号分隔）。
// 未关闭、上游告警还在响、30 分钟内有活动才算宿主。
//
// 作用域按三档退化，越往下越宽、也越容易误并：
//
//  1. teamless（告警层无团队）：按 cluster —— 没有 cluster 时不限制
//  2. crossTeamEvidence：孤儿单带 cluster 时按 cluster
//  3. 默认：同团队（team 是天然的业务隔离，最保守）
//
// 第 1 档只在 ALERTD_TEAMLESS=true 时用，且必须与依赖证据门同时开启。
func (s *Store) findHost(ctx context.Context, tx pgx.Tx, ev AlertEvent, fromClasses []string, equal string) (string, error) {
	if len(fromClasses) == 0 {
		return "", nil
	}
	args := []any{ev.TeamName, fromClasses}
	scope := "t.team_name = $1"
	switch {
	case s.teamless:
		// 无团队：按集群限定；集群也缺（历史告警 / 集群外资源）就不限定。
		// 这里放宽是有代价的，所以 evidence 门在下一层再校验一次。
		if cluster := strings.TrimSpace(ev.Labels["cluster"]); cluster != "" {
			args = append(args, cluster)
			scope = fmt.Sprintf("a.labels->>'cluster' = $%d", len(args))
		} else {
			scope = "true"
		}
	case s.crossTeamEvidence:
		// 与 teamless 的差别：这里只在"孤儿单带 cluster"时才放大范围，
		// 没带 cluster 就退回同团队（历史行为，避免跨集群误并）。
		if cluster := strings.TrimSpace(ev.Labels["cluster"]); cluster != "" {
			args = append(args, cluster)
			scope = fmt.Sprintf("a.labels->>'cluster' = $%d", len(args))
		}
	}
	q := fmt.Sprintf(`
		SELECT t.id::text
		FROM core_tickets t
		JOIN core_ticket_alerts a ON a.ticket_id = t.id
		WHERE %s
		  AND t.status IN ('open', 'in_progress')
		  AND a.status = 'firing'
		  AND a.fault_class = ANY($2::text[])
		  AND a.last_seen > now() - interval '30 minutes'`, scope)
	if strings.TrimSpace(equal) != "" {
		dims := map[string]string{}
		for _, d := range strings.Split(equal, ",") {
			d = strings.TrimSpace(d)
			if d != "" && ev.Labels[d] != "" {
				dims[d] = ev.Labels[d]
			}
		}
		// 维度取不到就不能抑制：宁可多建一张单，也不要错误地把别人的
		// 告警吞进不相干的单里。
		if len(dims) == 0 {
			return "", nil
		}
		b, _ := json.Marshal(dims)
		args = append(args, string(b))
		q += fmt.Sprintf(" AND a.labels @> $%d::jsonb", len(args))
	}
	q += " ORDER BY t.updated_at DESC LIMIT 1"

	var id string
	err := tx.QueryRow(ctx, q, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// attachEvidence 把一条证据告警挂到宿主单上。
//
// 不走 create/reopen：宿主单的状态、处理人都不该因为一条证据改变。
// 挂上之后必须重算类别（证据集合变了），所以清空 fault_class 并打 needs_eval。
func (s *Store) attachEvidence(ctx context.Context, tx pgx.Tx, host string, ev AlertEvent,
	class, appID, appService string, labels []byte, why string) error {
	inserted, err := s.linkAlert(ctx, tx, host, ev, appID, appService, class, "evidence")
	if err != nil {
		return err
	}
	if inserted {
		// 只有出现新规则才清类别并重算；同类续报每次都清会让类别来回漂。
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets
			SET updated_at = now(), fault_class = '',
			    needs_eval = true, needs_eval_at = now()
			WHERE id = $1`, host); err != nil {
			return err
		}
		body := fmt.Sprintf("%s：规则 %s，对象 %s。已并为本单证据，不单独建单。",
			why, ev.RuleName, firstNonEmpty(ev.Target, "未知"))
		if err := addEvent(ctx, tx, host, "comment", "", "告警系统", body, "", ""); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE core_tickets SET updated_at = now() WHERE id = $1`, host); err != nil {
		return err
	}
	return nil
}

// createEvidenceOrphan 没有宿主时建一张安静的孤儿单，等宿主出现后再被吸收。
// 丢弃是不行的：它可能是某个还没建单的故障的第一条线索。
func (s *Store) createEvidenceOrphan(ctx context.Context, tx pgx.Tx, ev AlertEvent, labels []byte,
	dec routeDecision, appID, appService, appOwner, appTier string) (string, bool, error) {
	// 同一 fingerprint 已经有未关闭的孤儿单 → 复用它，别再插一张。
	// 直接 INSERT 会撞 uk_core_tickets_open_fp，整条告警就丢了。
	if id, _, _, err := openTicketOf(ctx, tx, ev.Fingerprint); err != nil {
		return "", false, err
	} else if id != "" {
		if _, err := s.linkAlert(ctx, tx, id, ev, appID, appService, dec.class, "evidence"); err != nil {
			return "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return id, false, nil
	}
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO core_tickets (id, code, title, description, status, severity, source,
			team_name, creator_name, alert_fingerprint, alert_labels, alert_value, rule_name, rule_id,
			app_id, app_service, app_owner, app_tier, fault_class, needs_eval, needs_eval_at)
		VALUES (gen_random_uuid(),
		        'INC-' || to_char(now(), 'YYYYMMDD') || '-' || lpad(nextval('core_ticket_code_seq')::text, 3, '0'),
		        $1, $2, 'open', $3, 'alert_evidence', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, true, now())
		RETURNING id::text`,
		ev.Title, evidenceWhy(dec, "证据暂存：未找到宿主工单，等宿主出现后并入"), ev.Severity, ev.TeamName, "告警系统",
		ev.Fingerprint, labels, ev.Value, ev.RuleName, ev.RuleID, appID, appService, appOwner, appTier,
		dec.class).Scan(&id)
	if err != nil {
		return "", false, fmt.Errorf("建证据单失败: %w", err)
	}
	if err := addEvent(ctx, tx, id, "create", "", "告警系统", "", "", "open"); err != nil {
		return "", false, err
	}
	if _, err := s.linkAlert(ctx, tx, id, ev, appID, appService, dec.class, "evidence"); err != nil {
		return "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return id, true, nil
}

// evidenceWhy 拼出"这条告警为什么没建单"的原因文案。
//
// 分档为 evidence 时**必须带上理由**：页面只显示"已并为本单证据，不单独建单"
// 的话，值班无法区分"规则本来就这么配"和"平台按重启次数降级的" ——
// 后者才是需要有人去看一眼阈值有没有配错的那种。
func evidenceWhy(dec routeDecision, base string) string {
	if dec.tierWhy == "" {
		return base
	}
	return base + "；平台分档：" + dec.tierWhy
}

// nullableUUID：空串要写成 NULL，否则 $n::uuid 会报 invalid input syntax。
func nullableUUID(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// severityRank 把 S1~S5 排成可比大小的等级（小 = 更严重）。用于
// 「平台分档能不能覆盖规则严重度」——只有**更严重**才覆盖，绝不降级。
//
// ⚠️ rca 包里也有一张同样的表（rca.severityRank，未导出）。这里不共用是因为
// 跨包共用要把"严重度等级"变成一个公共概念，而两处用途不同：
// rca 那张是"够不够格进模型"的门槛，这里这张是覆盖比较。
// 真正要小心的是**取值范围必须一致**（S1~S5），否则两个包对"严重"的排序会分叉。
//
// 三个边界值刻意分开处理，因为「缺失」和「写错」的处置必须不同：
//
//	""        → 99   规则**没写**严重度 = 没定过级，平台该覆盖（否则 >10 次也升不到 S1）
//	未知非空  → 0    拼错/字典外的值（如 P0）：当作最严重**不覆盖** ——
//	                 悄悄把一个我们不认识的级别改掉，等于替作者改了他的意图
//	S1~S5     → 1~5
func severityRank(sev string) int {
	switch s := strings.ToUpper(strings.TrimSpace(sev)); s {
	case "":
		return 99
	case "S1":
		return 1
	case "S2":
		return 2
	case "S3":
		return 3
	case "S4":
		return 4
	case "S5":
		return 5
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// linkAlert 把告警挂到工单上（关联告警表）。
//
// 同一张单、同一条告警重复触发只更新状态和触发值 —— 这张表是「当前这单
// 牵扯到哪些告警」的快照，不是事件流水（流水在 core_alert_events）。
func (s *Store) linkAlert(ctx context.Context, tx pgx.Tx, ticketID string, ev AlertEvent,
	appID, appService, faultClass, roleOverride string) (bool, error) {
	role := "root"
	if roleOverride != "" {
		role = roleOverride
	} else if s.faultTree != nil && faultClass != "" {
		// 归因：这条告警是不是"别人的后果"。
		//
		// 判据是「**它声明的上游**在响吗」，不是「同集群有没有 infra 在响」（US-504）。
		// 改造前用的是后者，有两个缺陷：
		//
		//	① 它把「不在根因层」当成了「是症状」的代理。双向节点（dependency：
		//	   PG 慢既可能是根因、也可能是宿主磁盘满的后果）标在 infra 层，
		//	   就永远不参与这条判定 —— 磁盘满引起的 PG 慢会被当成根因。
		//	② 它数的是"任意 infra 告警"，其中**包含告警自己**：dependency 在响
		//	   时它会数到自己，于是把自己降成证据（一条告警同时是根因和症状）。
		//	   按 CauseOf 问上游天然没有这个问题 —— 自环边在建边时就被拒了。
		//
		// 顺带统一口径：抑制边走 fault_edges，role 降级也走 fault_edges。
		// 改造前两套"上游在响"各判一次，会一个降级一个不降级（PRD 03 §2.1 缺口 3）。
		if roleFor(s.faultTree.IsRoot(ctx, faultClass),
			s.faultTree.Bidirectional(ctx, faultClass),
			upstreamFiring(ctx, tx, ev.TeamName, ev.Labels["cluster"],
				s.faultTree.CauseOf(ctx, faultClass))) {
			role = "evidence"
		}
	}
	var existed bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM core_ticket_alerts WHERE ticket_id = $1 AND fingerprint = $2)`,
		ticketID, ev.Fingerprint).Scan(&existed); err != nil {
		return false, err
	}
	// 标签单独序列化：RCA 靠它定位 pod / 节点 / namespace，
	// 传空 map 时 pgx 会写成 'null'，查询侧要当心。
	labels, err := json.Marshal(ev.Labels)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO core_ticket_alerts (ticket_id, fingerprint, rule_id, rule_name, app_id, app_service,
			status, value, fault_class, role,
			severity, target, labels, fired_at, rule_for_seconds, rule_note)
		VALUES ($1,$2,$3,$4,$5,$6,'firing',$7,$8,$9,$10,$11,$12,$13,$14,$15)
		ON CONFLICT (ticket_id, fingerprint) DO UPDATE
		SET status = 'firing', value = EXCLUDED.value, last_seen = now(), recovered_at = NULL,
		    rule_name = EXCLUDED.rule_name, fault_class = EXCLUDED.fault_class, role = EXCLUDED.role,
		    severity = EXCLUDED.severity, target = EXCLUDED.target, labels = EXCLUDED.labels,
		    fired_at = COALESCE(core_ticket_alerts.fired_at, EXCLUDED.fired_at),
		    rule_for_seconds = EXCLUDED.rule_for_seconds,
		    rule_note = EXCLUDED.rule_note`,
		ticketID, ev.Fingerprint, ev.RuleID, ev.RuleName, appID, appService, ev.Value, faultClass, role,
		ev.Severity, ev.Target, labels, ev.At, int(ev.RuleFor.Seconds()), ev.RuleNote)
	if err != nil {
		return false, err
	}
	return !existed, nil
}

// roleFor 决定这条告警在单上的角色（root / evidence）—— US-504 的判定内核。
//
// 抽成纯函数是为了能直接行为断言：这段逻辑原本埋在带 DB 的事务里，
// 本项目至今没有真连库测试，等于没人测它。而它错起来完全无声 ——
// 徽标只是把「根因」显示成「症状」，页面上看起来一切正常。
//
// 三个输入，两条规则：
//
//	isRoot        这条告警的类别在根因层（layer=infra）
//	bidirectional 这个类别既可当根因也可当症状（US-504 新增）
//	upstreamFiring 它**声明的上游**此刻有没有在响
//
// 规则：
//
//	根因层且非双向  → root（不参与降级；它的上游只是"配了边"，与这条告警的因果关系不成立）
//	其余（症状层，或双向） → 上游在响 ⇒ evidence，否则 root
//
// 为什么双向节点要和症状层**同一条路**：双向节点的语义就是"这次它站在哪一侧，
// 取决于它上面有没有人在响"。上游在响 ⇒ 本次它是后果；上游安静 ⇒ 本次它是根因。
// 这正是 layer 二值化表达不出来的那件事。
func roleFor(isRoot, bidirectional, upstreamFiring bool) bool {
	if isRoot && !bidirectional {
		return false // 不可降级
	}
	return upstreamFiring
}

// upstreamFiring 上游类别里有没有正在响的告警（US-504）。
//
// 与 hasInfraFiring 的区别是**判据从"层级"换成了"因果边声明的上游"**：
//
//	hasInfraFiring：同集群有没有**任意** infra 层告警在响
//	upstreamFiring：有没有**属于 CauseOf(本类别) 的那些类别**的告警在响
//
// 后者才回答得了"这条告警是不是别人的后果"。前者的反例：
// k8s 控制面在响 + 同一个 cluster 里有条 5xx —— 按旧判据 5xx 会被降成
// k8s 的症状，而 k8s→service 这条边确实也在配置里，结论碰巧对了；
// 但换成"node 磁盘满 + PG 慢"就错了：node→dependency 这条边 2026-12-10
// 之前**根本不存在**（迁移 0053 补上），所以旧判据看的是"有没有 infra 在响"
// 而不是"PG 的上游在不在响"——依赖的是"infra 告警之间的粒度恰好一致"这个巧合。
//
// causes 为空（类别没有上游、或类别不存在）时返回 false：
// 问不出上游就**不降级**，保持 root。保守方向的错只是少降一条证据，
// 激进方向的错是"把根因标成症状"——后者会让真正的根因单没人看。
func upstreamFiring(ctx context.Context, tx pgx.Tx, team, cluster string, causes []string) bool {
	if len(causes) == 0 {
		return false
	}
	var n int
	// 维度归属与 hasInfraFiring 保持一致：优先按 cluster（跨团队下按团队筛
	// 会永远查不到 infra 告警），没有 cluster 的历史数据才退回团队。
	err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM core_ticket_alerts a
		JOIN core_tickets t ON t.id = a.ticket_id
		WHERE a.status = 'firing'
		  AND a.fault_class = ANY($3::text[])
		  AND a.last_seen > now() - interval '30 minutes'
		  AND (
		        ($2 <> '' AND a.labels->>'cluster' = $2)
		     OR ($2 = '' AND t.team_name = $1)
		  )`, team, cluster, causes).Scan(&n)
	return err == nil && n > 0
}

// onResolved 只在工单上留一条评论，不改状态。
func (s *Store) onResolved(ctx context.Context, ev AlertEvent) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id, status, _, err := openTicketOf(ctx, tx, ev.Fingerprint)
	if err != nil {
		return err
	}
	// 不管有没有提示，关联告警的状态都要更新：它已经恢复了
	if _, err := tx.Exec(ctx, `
		UPDATE core_ticket_alerts SET status = 'resolved', last_seen = now(), recovered_at = now()
		WHERE fingerprint = $1`, ev.Fingerprint); err != nil {
		return err
	}

	if id == "" || status == "resolved" {
		// 没有单，或人已经标了解决 —— 都不需要再提示
		return tx.Commit(ctx)
	}
	body := fmt.Sprintf("告警已恢复（规则 %s，触发值 %.2f）。状态未自动变更，请确认是否真的解决。", ev.RuleName, ev.Value)
	if err := addEvent(ctx, tx, id, "comment", "", "告警系统", body, status, status); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
