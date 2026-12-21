package rca

// 把平台已有的上下文拼成一次提问。
//
// 刻意不让模型自己去查工单/历史：这些数据在业务库里，Holmes 拿不到；
// 而指标、日志、链路它自己能查——所以只给它「定位信息」，不给结论。
//
// 这个文件里的措辞几乎每一条都对应一次真实误判。改之前先想清楚：
// 删掉一句「级别是影响面不是因果」，模型就会把 S1 的 5xx 当根因。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

func (s *Service) buildAsk(ctx context.Context, ticketID string) (string, map[string]any, []ticket.TicketAlert, error) {
	return s.buildAskScoped(ctx, ticketID, "")
}

// buildAskScoped 组装事实包。incidentID 非空 = 实例级调查（ADR 0002 Q6）：
// 告警取该实例下**全部成员工单**的，并在开头说明覆盖面，免得模型以为
// 自己只看一张单。
func (s *Service) buildAskScoped(ctx context.Context, ticketID, incidentID string) (string, map[string]any, []ticket.TicketAlert, error) {
	t, err := s.tickets.Get(ctx, ticketID)
	if err != nil {
		return "", nil, nil, err
	}
	alerts, err := s.tickets.Alerts(ctx, ticketID)
	if incidentID != "" {
		alerts, err = s.tickets.AlertsByIncident(ctx, incidentID)
	}
	if err != nil {
		return "", nil, nil, err
	}
	// 集群标签只从告警标签里取：工单表没有 cluster 列，而告警一定带
	// （规则本身就按集群分组）。取第一条非空的即可，同一张单不会跨集群。
	cluster := ""
	var ruleNames []string
	for _, a := range alerts {
		if cluster == "" && a.Labels != nil {
			cluster = strings.TrimSpace(a.Labels["cluster"])
		}
		ruleNames = append(ruleNames, a.RuleName)
	}

	var b strings.Builder
	if incidentID != "" {
		// 实例级：先说清「这次看的是一次故障的全貌，不是一张单」。
		// 不说的话模型会只盯宿主单（通常是 5xx 那张），把根因写成它的症状。
		fmt.Fprintf(&b, "这是一次**故障实例**（一次故障的全貌）的根因分析，不是单张工单。\n")
		fmt.Fprintf(&b, "该实例下共有 %d 条告警（来自多张工单，它们同属这一次故障）。\n", len(alerts))
		fmt.Fprintf(&b, "宿主工单 %s：%s\n", t.Code, t.Title)
	} else {
		fmt.Fprintf(&b, "工单 %s：%s\n", t.Code, t.Title)
	}
	fmt.Fprintf(&b, "级别 %s，团队 %s，状态 %s\n", t.Severity, t.TeamName, t.Status)
	if strings.TrimSpace(t.Description) != "" {
		fmt.Fprintf(&b, "描述：%s\n", strings.TrimSpace(t.Description))
	}
	// 故障类别：规则树按整单求值的结果。作用域只是缩小搜索空间，不是结论——
	// 写成「仅供参考」是为了让模型去验证，而不是照着编。
	// 优先用整单求值的结果；老单没有（功能上线前建的）就退回按告警汇总。
	if fc := strings.TrimSpace(t.FaultClass); fc != "" {
		fmt.Fprintf(&b, "故障类别（规则树按整单求值，仅供参考，需自行验证）：%s\n", fc)
		if rb := strings.TrimSpace(t.FaultRunbook); rb != "" {
			fmt.Fprintf(&b, "该类别的处置建议（规则树配置，不是结论）：%s\n", truncate(rb, 300))
		}
	} else if classes := alertClasses(alerts); len(classes) > 0 {
		fmt.Fprintf(&b, "故障类别（按告警规则分类汇总，仅供参考，需自行验证）：%s\n", strings.Join(classes, "、"))
	}

	if len(alerts) > 0 {
		b.WriteString("关联告警（按触发时间排列，触发时间 ≠ 故障开始时间）：\n")
		b.WriteString("  ⚠️ 触发时间 = 指标开始异常 + 该规则的 for 时长（各规则不同，常见 1~5 分钟），\n")
		b.WriteString("  所以不同规则的触发先后**不能**直接当因果顺序：S3 的磁盘告警可能比 S1 的 5xx\n")
		b.WriteString("  晚触发好几轮，但它才是原因。\n")
		b.WriteString("  标了「指标异常始于」的已按规则表达式反推过，直接拿它做时间线，不要再重复查；\n")
		b.WriteString("  只标了「规则 for」的表示反推失败，按「触发时间 - for」估算，必要时用 delta/rate 确认。\n")
		b.WriteString("  ⚠️ 反推自**区间函数**（increase/delta/rate 这类）的起点只是上界：单个标注里会写明那段\n")
		b.WriteString("  不确定性，别把一个上界当精确时刻去卡因果边界（真实起点可能更早一个窗口长度）。\n")
		b.WriteString("  ⚠️ 级别是「影响面」不是「因果」：S1 往往是被用户看见的结果（5xx、不可用），\n")
		b.WriteString("  真正的原因常常藏在 S2/S3 里（磁盘、连接数、CPU、慢查询）。\n")
		b.WriteString("  几条时间完全相同说明是批量投递到达。\n")
		for i, a := range alerts {
			// 老数据的告警级是空的（这一列是本次迁移才加的），退回工单级，
			// 否则 prompt 里会出现「[ ] 规则名」这种残缺信息
			sev := a.Severity
			if sev == "" {
				sev = t.Severity
			}
			fmt.Fprintf(&b, "%d. [%s] %s", i+1, sev, a.RuleName)
			if a.Target != "" {
				fmt.Fprintf(&b, " @ %s", a.Target)
			}
			// 触发时间回落到 first_seen：告警链路的 first_trigger_time 常是 0，
			// 存下来 fired_at 会是空。缺了时间模型只能猜。
			fired := a.FiredAt
			if fired == nil {
				fired = &a.FirstSeen
			}
			fmt.Fprintf(&b, "（触发于 %s", fired.In(cst).Format("2006-01-02 15:04"))
			if a.RecoveredAt != nil {
				fmt.Fprintf(&b, "，恢复于 %s", a.RecoveredAt.In(cst).Format("2006-01-02 15:04"))
			}
			b.WriteString("）")
			// 症状起点：反推成功给精确时刻，失败只给 for 让模型自己估算。
			// 这两种标注必须能区分——模型看到精确值就不会再去查一遍。
			if a.SymptomStartedAt != nil {
				fmt.Fprintf(&b, "，**指标异常始于 %s**", a.SymptomStartedAt.In(cst).Format("2006-01-02 15:04"))
				if a.RuleForSeconds > 0 {
					fmt.Fprintf(&b, "（规则 for %s，已反推）", humanizeSeconds(a.RuleForSeconds))
				}
				// US-505：区间函数（increase/delta/rate 这类）的值是"一段窗口内
				// 的变化量"，所以"第一个越界样本点"只是**上界** —— 指标真正开始
				// 变化的时刻可能更早（最多早一个区间窗口长度）。
				//
				// 必须写在 SymptomStartedAt != nil 这个分支**里面**：区间函数
				// 反推成功时 SymptomStartedAt 是有值的，如果把它写成平级的
				// else if，就永远走不到（被上面的分支吃掉）—— 而"提示没出现"
				// 与"这条不是区间函数"在页面上长得一样。
				if a.SymptomSource == "range_expr" {
					fmt.Fprintf(&b, "；⚠️ 该时刻由区间函数（increase/delta/rate 这类）反推，"+
						"是**窗口内第一个越界点**，真实起点可能更早（最多早一个区间窗口长度）——"+
						"判断因果顺序时把这段不确定性算进去，别把它当精确值")
				}
			} else if a.SymptomSource == "persistent" {
				// 反推扫到的越界点贴着回看窗起点：这一整段指标都在越界。
				// 这是「这条告警本身可能不该报」的最强证据，必须显式写出来——
				// 留空的话模型只会看到「起点未反推」，然后硬找一个根因。
				//
				// ⚠️ 只能说"至少最近 N 分钟"（N = 回看窗），不能说"6 小时前就已越界"：
				// 我们只回看了 symptomLookback 那么远，更早的情况没有查过。
				// 原实现写的是"6 小时"（等于 symptomMaxAge），而那个判据在
				// 30 分钟的回看窗里恒不成立 —— 整段话从未真正出现过（见 findOnset）。
				fmt.Fprintf(&b, "，**指标至少在最近 %s 内一直越界**（规则 for %s）：本轮没有新的故障起点，"+
					"先怀疑阈值配错或长期状态（如 exporter 的 CPU limit 一直偏小），不要把它当成本次变更的后果",
					humanizeDuration(symptomLookback), humanizeSeconds(a.RuleForSeconds))
			} else if a.RuleForSeconds > 0 {
				fmt.Fprintf(&b, "（规则 for %s，起点未反推）", humanizeSeconds(a.RuleForSeconds))
			}
			b.WriteString("\n")
			// 告警标签：指标类规则没有 target，定位对象（哪个 pod、哪个节点、
			// 哪个命名空间）只在这里。没有它模型只能猜。
			if lbl := alertLabels(a.Labels); lbl != "" {
				fmt.Fprintf(&b, "  对象标签：%s\n", lbl)
			}
			fmt.Fprintf(&b, "  触发值：%.2f\n", a.Value)
			if note := strings.TrimSpace(a.RuleNote); note != "" {
				fmt.Fprintf(&b, "  规则说明：%s\n", truncate(note, 300))
			}
		}
	}

	// 同团队最近 10 分钟的**其他单**告警。
	//
	// 级联告警常常跨规则甚至落在别的工单上——超过并单窗口的会新开一张单。
	// 只看本单的告警，等于把「先发生的原因」挡在证据之外，模型只能对着
	// 结果告警（5xx/超时）说是业务代码 bug。
	if siblings := s.siblingAlertsOf(ctx, t.TeamName, cluster, ticketID, incidentID, 10*time.Minute); len(siblings) > 0 {
		b.WriteString("\n同集群最近 10 分钟的其他告警（可能与本单同属一次故障；**先发生的更可能是原因**，不要只看本单的告警就下结论。标了团队的是其他团队的单，结论里可以引用，但处置建议不要越界）：\n")
		for _, a := range siblings {
			fmt.Fprintf(&b, "- 工单 %s（%s）：[%s] %s", a.code, a.team, a.severity, a.rule)
			if a.target != "" {
				fmt.Fprintf(&b, " @ %s", a.target)
			}
			fmt.Fprintf(&b, "（触发于 %s", a.firedAt.In(cst).Format("2006-01-02 15:04"))
			if a.recoveredAt != nil {
				fmt.Fprintf(&b, "，恢复于 %s", a.recoveredAt.In(cst).Format("2006-01-02 15:04"))
			}
			b.WriteString("）\n")
		}
	}

	// 跨团队的上游告警：基础设施与业务拆成两个团队后，最关键的根因告警
	// 往往在另一张单上。这里按「规则树因果边 + 同集群 + 时间窗」拉过来，
	// 只给规则/对象/时间/工单号，不带对方标签全集。
	//
	// 标注「他队」是刻意的：模型可以把它当线索，但不该建议去改别人的资源。
	if class := ticketClass(t.FaultClass, alerts); class != "" {
		if up := s.upstreamAlertsOf(ctx, ticketID, incidentID, class, cluster, 30*time.Minute); len(up) > 0 {
			fmt.Fprintf(&b, "\n同集群、其他团队的疑似上游告警（按规则树因果边从 %s 反查，**仅供参考、需自行验证**；这些单属于别的团队，处置建议不要越界）：\n", class)
			for _, a := range up {
				fmt.Fprintf(&b, "- 工单 %s（%s）：[%s] %s", a.code, a.team, a.severity, a.rule)
				if a.target != "" {
					fmt.Fprintf(&b, " @ %s", a.target)
				}
				fmt.Fprintf(&b, "（类别 %s，触发于 %s，值 %.2f）\n", a.class, a.firedAt.In(cst).Format("2006-01-02 15:04"), a.value)
			}
			b.WriteString("  （它可能才是根因，也可能只是同集群的另一个故障；用时间线判断，别直接照抄。）\n")
		}
	}

	// 依赖与基础设施健康快照：必须排在服务拓扑**之前**。
	//
	// 拓扑只覆盖 service→service（Istio 侧车或 OTel 的 http_client），
	// 中间件那一层根本不在图上；模型顺着拓扑走，到应用的下游就断了。
	// 这一段是平台自己查的，不消耗模型的工具预算。
	pf := s.preflight(ctx, cluster)
	if text := pf.Text(); text != "" {
		b.WriteString("\n")
		b.WriteString(text)
	}

	// 服务调用拓扑：优先 Istio 遥测，没有 Istio 的集群退回 OTel 客户端指标。
	if edges, src := s.topology(ctx, cluster); len(edges) > 0 {
		if src == "otel" {
			fmt.Fprintf(&b, "服务调用拓扑（应用 OTel 客户端指标，近 15 分钟，仅集群 %s；**只有埋了 http_client 埋点的服务能作为调用方出现**，其余服务只会在被调用时出现）：\n", cluster)
		} else {
			fmt.Fprintf(&b, "服务调用拓扑（Istio 遥测，近 15 分钟，仅集群 %s；**仅含注入 sidecar 的服务**，不在其中不代表服务不存在）：\n", cluster)
		}
		b.WriteString(topoLines(edges))
		switch src {
		case "otel":
			b.WriteString("  （5xx=被调方服务端出错；4xx=调用方请求有问题，或鉴权/限流拦截。本集群无 sidecar，没有 response_flags 可用）\n")
			fmt.Fprintf(&b, "要看某条边的请求量与错误分布用 `sum by (job, net_peer_name, http_status_code) (rate(http_client_duration_milliseconds_count{cluster=%q}[5m]))`；"+
				"服务自身的 QPS/5xx/延迟用 `http_requests_total` 与 `http_server_duration_milliseconds_bucket`（不需要网格）。\n", cluster)
		default:
			b.WriteString("  （5xx=被调方服务端出错；4xx=调用方请求有问题，或鉴权/限流拦截；flags 是 Envoy 的失败归类：UF 上游连接失败/目标不可达、UO 溢出（连接池或队列满）、NR 无匹配路由、UT 上游超时、UR 上游主动拒绝。带有 flags 的边先按网格层查，不要直接归因到业务代码）\n")
			fmt.Fprintf(&b, "需要多跳上下游时用 `sum by (source_workload, destination_workload) (rate(istio_requests_total{reporter=\"destination\", cluster=%q}[5m]))`。\n", cluster)
		}
	}

	// 历史根因：人工确认过的结论，是最强的先验。
	//
	// 本期不做 embedding 语义召回（rca_knowledge），退化成「同团队最近 5 条」。
	// 命中率低一些，但比没有强；而且误命中会被推理纪律约束住。
	if rows, err := s.db.Query(ctx, `
		SELECT code, title, root_cause FROM core_tickets
		WHERE team_name = $1 AND id <> $2::uuid AND root_cause <> ''
		ORDER BY COALESCE(resolved_at, updated_at) DESC LIMIT 5`, t.TeamName, ticketID); err == nil {
		var any bool
		for rows.Next() {
			var code, title, rc string
			if rows.Scan(&code, &title, &rc) != nil {
				continue
			}
			if !any {
				b.WriteString("同团队历史根因（人工确认过，但可能已过时；仅在**同类告警**时作假设参考，与本轮证据冲突时以本轮为准）：\n")
				any = true
			}
			fmt.Fprintf(&b, "- %s %s：%s\n", code, title, condenseAnalysis(rc, 140))
		}
		rows.Close()
	}

	// 时间线里的处置动作：有人已经试过什么，避免重复建议
	if events, err := s.tickets.Events(ctx, ticketID); err == nil {
		var acted bool
		for _, e := range events {
			if e.Kind == "comment" && strings.TrimSpace(e.Body) != "" {
				if !acted {
					b.WriteString("已经有人留言（避免重复建议）：\n")
					acted = true
				}
				fmt.Fprintf(&b, "- %s\n", truncate(e.Body, 100))
				break // 只取第一条，够表明「有人在跟」
			}
		}
	}

	b.WriteString("\n请结合上面的信息，用你能访问的指标、日志、链路数据定位原因。\n")
	b.WriteString("要求：\n")
	b.WriteString("1. 给 1-3 条候选根因，按可能性从高到低排序；\n")
	b.WriteString("2. 每条都要指出证据来源（具体指标名/日志片段/Pod/trace），没有证据的猜测明确标注为猜测；\n")
	b.WriteString("3. 每条附一句如何排除或验证；\n")
	b.WriteString("4. 查不到数据就直说查不到，不要用通用经验硬编一个原因。\n")

	// 平台事实：所有告警共享的「世界模型」。放这里而不是塞进每份手册，
	// 是因为它们与告警类型无关，重复写会不一致。
	b.WriteString("\n平台事实（影响你怎么查）：\n")
	if cluster != "" {
		fmt.Fprintf(&b, "- 本工单的数据在集群 %q（指标/日志/链路都按这个标签存）。**查任何数据都必须带 cluster=%q 过滤**，否则会混入别的集群，结论会错。\n", cluster, cluster)
	} else {
		b.WriteString("- 本工单的告警没有带可用的 cluster 标签。先确认数据属于哪个集群，不要不加过滤就查。\n")
	}
	b.WriteString("- 告警规则在 `alerting/rules/*.yaml`（配置即代码），不在 VictoriaMetrics 的 rules API（本集群没 vmalert，那个接口恒为空），你的工具集里也没有读仓库的接口。查不到规则是正常的，不要据此推断规则写错；\n")
	b.WriteString("- 指标在 VictoriaMetrics，日志在 Loki，链路在 Tempo（应用通过 OTel 上报，不是 sidecar 抓的）；\n")
	// 保留期必须写死：模型判断「连接数 76 算不算高」时会本能地找历史基线，
	// 从 7d 一路试到 365d，而 VM 只留 14 天——每次都是空结果，它不会停，
	// 最后步数预算全烧在无效查询上。
	b.WriteString("- **指标只保留约 14 天**，更早的时间窗必然返回空。要历史基线一律用 `max_over_time(...[7d])` / `avg_over_time(...[7d])`，**不要试 30d 以上的窗口**。\n")
	// 拓扑的盲区：到中间件那层就断了。不写这句，模型会把 5xx 一律归因到应用代码。
	b.WriteString("- **服务拓扑只覆盖服务之间的调用**（Istio/OTel 的 http 指标），到数据库/缓存的依赖不在图上，「拓扑里没有下游」不等于「它不依赖任何东西」。应用服务普遍依赖同集群的中间件（Redis / PostgreSQL / 消息队列）；查应用 5xx 时，中间件的健康必须单独确认一次。\n")
	b.WriteString("- **网关的熔断器**：日志出现 `circuit open, fast fail` 时，被熔断的下游会被网关直接短路，它的 QPS 和错误数都会塌到接近 0。**所以不能按错误量大小判断谁是被影响者**——真正挂掉的下游往往看起来最安静，而网关因为承接了全部失败反而排第一。有熔断迹象时，以网关日志里的 target / 调用 URL 定位下游，不要用错误率排序。\n")
	// 标签真值表：这两个名字猜错都是静默空结果，模型会误以为「没有数据」，
	// 然后换时间窗反复重试。
	b.WriteString("- **标签真值表**（写错不会报错，只会静默返回空）：应用指标的 HTTP 状态码标签是 `http_status_code`（**不是** `status` / `code`）；请求路径是 `http_route`；集群标签的值**只能用工单里给的那个**，不要写成 `VictoriaMetrics` / `prometheus` 之类的组件名。\n")

	// 推理纪律：与告警类型无关，永远带上。踩过的坑，不是理论要求。
	b.WriteString("\n推理纪律（必须遵守）：\n")
	b.WriteString("- 上面的时间都是东八区（UTC+8）。指标里的 unix 时间戳换算后必须与你判断的时间窗对齐，对不上的事件不要当成同一次；\n")
	b.WriteString("- 历史工单的结论只适用于同类告警；不同规则（如丢包 vs OOM）之间不要互相套用；\n")
	b.WriteString("- **告警事件通常不带实例标签**（target 为空是常态，不是数据缺失）。**不要凭规则名猜 instance / pod**——猜错的标签查询直接返回空。先做聚合定位：`max by (instance, pod) (<指标>)`、`up{cluster=\"...\"}`、或 `kube_pod_info{namespace=\"...\"}` 列出候选实例，再针对具体实例细查；\n")
	b.WriteString("- **时间窗必须覆盖告警发生的时刻**（工单里有），不要用 offset 做长时间回看：`offset 408h` 这种写法超出 14 天保留期必然为空。要看增长趋势用 `delta(...[6h])` / `max_over_time(...[7d])` / `predict_linear`，不要用 offset；\n")
	b.WriteString("- 查询结果为空时**换维度**（换指标、换聚合方式），不要在同一指标上反复微调标签或时间窗——那是预算耗尽的主因。**同一个查询连续 2 次返回空就必须换指标**；\n")
	b.WriteString("- **候选根因必须早于「该告警对应指标开始异常」的时刻**，而不是早于告警的触发时间。触发时间通常比故障起点晚 1~5 分钟，拿它当因果边界会误杀 for 窗口内已经开始的原因。晚于指标异常起点的事件只能作为后果或后续影响，不能当原因。距告警超过 6 小时的变更，除非有渐进式故障的证据链（如磁盘缓慢写满），否则不要列为候选根因；\n")
	b.WriteString("- 引用任何时间**必须带完整日期**（写「10-27 00:29」而不是「00:29」），不要自己换算；\n")
	b.WriteString("- 数据源：**指标优先**。容器为何退出看 `kube_pod_container_status_terminated_reason`（只有当前处于 terminated 的容器有值）与 `kube_pod_container_status_restarts_total` 的窗口内增量，不是日志；\n")
	b.WriteString("  日志能查就用，查不到时换标签形态（`{namespace=\"x\"}` ↔ `{instance=~\"x/.*\"}`）各试一次再下结论。\n")

	// 本类告警的排查要点：按规则名匹配，命中才带上。
	// 不同类型的最佳实践会互相干扰（OOM 看重启、延迟看分位数），全塞一起
	// 模型会拿错尺子。第三个参数是 preflight 探测到异常的组件：只有它们
	// 的手册才值得一并加载。
	// pf 可能为 nil（没配 VM 或告警没带 cluster），不能直接取字段
	badComponents := map[string]bool{}
	if pf != nil {
		badComponents = pf.BadComponents
	}
	if pbs := s.playbooks(ctx, cluster, ruleNames, badComponents); len(pbs) > 0 {
		for _, p := range pbs {
			if p.Dependency {
				fmt.Fprintf(&b, "\n依赖组件的排查要点（**本单告警的对象依赖它**，一并给出；%s）：\n%s\n",
					p.Name, strings.TrimSpace(p.Body))
				continue
			}
			fmt.Fprintf(&b, "\n本类告警的排查要点（%s）：\n%s\n", p.Name, strings.TrimSpace(p.Body))
		}
	}

	meta := map[string]any{
		"ticket_id":   t.ID,
		"ticket_code": t.Code,
		"source":      "ops-hub",
	}
	if incidentID != "" {
		// 实例级调查要告诉模型「这次覆盖面是整组」：多 Agent 侧会按
		// ticket_id 去查 ops-hub 的故障树上下文，漏了 incident_id 它就
		// 只会看到宿主单那一张。
		meta["incident_id"] = incidentID
	}
	return b.String(), meta, alerts, nil
}

// alertClasses 汇总本单告警的故障类别（去重、保序）。空类别不写。
func alertClasses(alerts []ticket.TicketAlert) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range alerts {
		c := strings.TrimSpace(a.FaultClass)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// alertSnapshotRows 冻结本次调查看到的告警集合，供页面展示「结论基于哪几条告警」。
//
// 不让模型自己在结论里写：它会漏、会概括错，改写格式后前后也不一致。
// 存结构化数据，可追溯性比模型自觉可靠。
func alertSnapshotRows(alerts []ticket.TicketAlert) []map[string]any {
	out := make([]map[string]any, 0, len(alerts))
	for _, a := range alerts {
		item := map[string]any{
			"rule":     a.RuleName,
			"severity": a.Severity,
		}
		if a.Target != "" {
			item["target"] = a.Target
		}
		if a.FiredAt != nil {
			item["fired_at"] = a.FiredAt.In(cst).Format("2006-01-02 15:04")
		}
		if a.SymptomStartedAt != nil {
			item["symptom_started_at"] = a.SymptomStartedAt.In(cst).Format("2006-01-02 15:04")
		}
		out = append(out, item)
	}
	return out
}

// siblingAlert 同集群其他工单上的一条告警（跨单/跨团队关联用）。
type siblingAlert struct {
	code        string
	team        string
	rule        string
	severity    string
	target      string
	firedAt     time.Time
	recoveredAt *time.Time
}

// upstreamAlert 他队单上、属于本单类别上游的一条告警。
type upstreamAlert struct {
	code     string
	team     string
	severity string
	rule     string
	target   string
	class    string
	firedAt  time.Time
	value    float64
}

// siblingAlerts 取同集群窗口内、其他工单的告警。
//
// 优先按 cluster 关联：基础设施和业务拆成两个团队后，按团队筛会把
// 「node 故障 → 应用 5xx」这条最重要的线索挡在门外。只有告警没带
// cluster（0030 之前的历史数据）时才退回同团队。
func (s *Service) siblingAlerts(ctx context.Context, teamName, cluster, ticketID string, window time.Duration) []siblingAlert {
	return s.siblingAlertsOf(ctx, teamName, cluster, ticketID, "", window)
}

// siblingAlertsOf 同 siblingAlerts，但可排除整个实例（实例级调查用）。
//
// 实例级调查已经把整组告警放进事实包了，这些「别的单的告警」里若含本组的，
// 会在 prompt 里出现两遍 —— 模型会以为自己发现了重复证据，甚至把它们
// 当成「另一个故障」。
func (s *Service) siblingAlertsOf(ctx context.Context, teamName, cluster, ticketID, incidentID string, window time.Duration) []siblingAlert {
	if teamName == "" && cluster == "" {
		return nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT t.code, t.team_name, ta.rule_name, ta.severity, ta.target,
		       COALESCE(ta.fired_at, ta.first_seen), ta.recovered_at
		FROM core_ticket_alerts ta
		JOIN core_tickets t ON t.id = ta.ticket_id
		WHERE ta.ticket_id <> $2::uuid
		  AND ($5::text = '' OR t.incident_id IS DISTINCT FROM $5::uuid)
		  AND (
		        ($3 <> '' AND ta.labels->>'cluster' = $3)
		     OR ($3 = '' AND t.team_name = $1)
		  )
		  AND ta.first_seen > now() - make_interval(secs => $4)
		ORDER BY COALESCE(ta.fired_at, ta.first_seen) ASC
		LIMIT 20`, teamName, ticketID, cluster, int(window.Seconds()), incidentID)
	if err != nil {
		// 关联告警是锦上添花：查不到不该让整次调查失败
		return nil
	}
	defer rows.Close()
	var out []siblingAlert
	for rows.Next() {
		var a siblingAlert
		if err := rows.Scan(&a.code, &a.team, &a.rule, &a.severity, &a.target, &a.firedAt, &a.recoveredAt); err != nil {
			continue
		}
		out = append(out, a)
	}
	return out
}

// upstreamAlerts 按因果边反查「同集群、其他团队」的上游告警。
//
// 只取 firing 且 30 分钟内有活动的：更早的上游告警即使是同一次故障，
// 也已经在别的窗口里处理过了，拉进来只会让模型把旧故障当新原因。
func (s *Service) upstreamAlerts(ctx context.Context, ticketID, class, cluster string, window time.Duration) []upstreamAlert {
	return s.upstreamAlertsOf(ctx, ticketID, "", class, cluster, window)
}

// upstreamAlertsOf 同 upstreamAlerts，可排除整个实例（口径同 siblingAlertsOf）。
func (s *Service) upstreamAlertsOf(ctx context.Context, ticketID, incidentID, class, cluster string, window time.Duration) []upstreamAlert {
	if class == "" || cluster == "" {
		return nil
	}
	causes := s.causes(ctx, class)
	if len(causes) == 0 {
		return nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT t.code, t.team_name, ta.severity, ta.rule_name, ta.target, ta.fault_class,
		       COALESCE(ta.fired_at, ta.first_seen), ta.value
		FROM core_ticket_alerts ta
		JOIN core_tickets t ON t.id = ta.ticket_id
		WHERE ta.ticket_id <> $1::uuid
		  AND ($5::text = '' OR t.incident_id IS DISTINCT FROM $5::uuid)
		  AND ta.status = 'firing'
		  AND ta.fault_class = ANY($2::text[])
		  AND ta.labels->>'cluster' = $3
		  AND COALESCE(ta.fired_at, ta.first_seen) > now() - make_interval(secs => $4)
		ORDER BY COALESCE(ta.fired_at, ta.first_seen) ASC
		LIMIT 5`, ticketID, causes, cluster, int(window.Seconds()), incidentID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []upstreamAlert
	for rows.Next() {
		var a upstreamAlert
		if err := rows.Scan(&a.code, &a.team, &a.severity, &a.rule, &a.target, &a.class, &a.firedAt, &a.value); err != nil {
			continue
		}
		out = append(out, a)
	}
	return out
}

// ticketClass 本单的类别：优先用按单求值的结果；老单没有就用告警类别，
// 但只在恰好一个类别时才用——多类别拼出来的不是「本单属于哪类」。
func ticketClass(ticketClass string, alerts []ticket.TicketAlert) string {
	if c := strings.TrimSpace(ticketClass); c != "" {
		return c
	}
	cs := alertClasses(alerts)
	if len(cs) == 1 {
		return cs[0]
	}
	return ""
}

// causes 查规则树的因果上游。Resolver 未配置时返回 nil（RCA 是可选增强）。
func (s *Service) causes(ctx context.Context, class string) []string {
	// faulttree 在 rca 里只作为只读依赖：rcad 启动时已装配 resolver。
	if s.faultTree == nil {
		return nil
	}
	return s.faultTree.CauseOf(ctx, class)
}

// alertLabelKeys 快照标签里值得给模型看的键，按信息量排序。
//
// 只取定位用的键：uid / prometheus / prometheus_replica / endpoint / __name__
// 这些是采集链路的内部标识，进 prompt 只会占预算，还会诱导模型去查一条
// 没有意义的时序。
var alertLabelKeys = []string{
	"cluster", "namespace", "pod", "container",
	"instance", "job", "service", "component", "layer",
}

// alertLabels 把标签 map 压成一行可读标签。键不在白名单或值为空的一律丢弃。
func alertLabels(kv map[string]string) string {
	if len(kv) == 0 {
		return ""
	}
	parts := make([]string, 0, len(alertLabelKeys))
	for _, k := range alertLabelKeys {
		if v := strings.TrimSpace(kv[k]); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, " ")
}
