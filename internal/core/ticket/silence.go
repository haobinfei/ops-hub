package ticket

// 告警静默：命中就不建单，事件照记。
//
// 匹配是「多维度 AND」：每个维度空着就不限制。规则名用 glob（和故障树一致）。
// 静默表在 core 库，alertd 和 core 共库，所以两边都能直接读。
//
// 为什么带缓存：alertd 每 30 秒评估一轮，85 条规则每条都要判一次静默。
// 每次查库没必要，30 秒 TTL 足够（改完静默半分钟内生效，与故障树一致）。

import (
	"context"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// Silence 一条静默规则。
type Silence struct {
	ID          string    `json:"id"`
	RulePattern string    `json:"rule_pattern"`
	Team        string    `json:"team"`
	LabelKey    string    `json:"label_key"`
	LabelValue  string    `json:"label_value"`
	StartsAt    time.Time `json:"starts_at"`
	EndsAt      time.Time `json:"ends_at"`
	Reason      string    `json:"reason"`
	CreatedBy   string    `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
	// 派生字段，给前端判断显示「进行中/已过期」
	Active bool `json:"active"`
}

// SilenceResolver 静默匹配器，内存缓存 + TTL。
type SilenceResolver struct {
	pool   *pgxpool.Pool
	mu     sync.RWMutex
	items  []Silence
	loaded time.Time
	ttl    time.Duration
}

func NewSilenceResolver(pool *pgxpool.Pool) *SilenceResolver {
	return &SilenceResolver{pool: pool, ttl: 30 * time.Second}
}

// reload 只载入当前时间窗内的静默（过期的不必进内存）。
func (r *SilenceResolver) reload(ctx context.Context) error {
	rows, err := r.pool.Query(ctx, `
		SELECT id::text, rule_pattern, team, label_key, label_value,
		       starts_at, ends_at, reason, created_by, created_at
		FROM core_alert_silences
		WHERE starts_at <= now() AND ends_at > now()
		ORDER BY ends_at`)
	if err != nil {
		return err
	}
	defer rows.Close()

	var items []Silence
	for rows.Next() {
		var s Silence
		if err := rows.Scan(&s.ID, &s.RulePattern, &s.Team, &s.LabelKey, &s.LabelValue,
			&s.StartsAt, &s.EndsAt, &s.Reason, &s.CreatedBy, &s.CreatedAt); err != nil {
			return err
		}
		s.Active = true
		items = append(items, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	r.mu.Lock()
	r.items, r.loaded = items, time.Now()
	r.mu.Unlock()
	return nil
}

func (r *SilenceResolver) ensure(ctx context.Context) error {
	r.mu.RLock()
	fresh := !r.loaded.IsZero() && time.Since(r.loaded) < r.ttl
	r.mu.RUnlock()
	if fresh {
		return nil
	}
	return r.reload(ctx)
}

// Match 判断一条告警是否被静默。命中返回该静默的 reason。
func (r *SilenceResolver) Match(ctx context.Context, ruleName, team string, labels map[string]string) (bool, string) {
	if err := r.ensure(ctx); err != nil {
		return false, "" // 查不到静默就当没静默（宁可多建单，不能漏）
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, s := range r.items {
		if s.matches(ruleName, team, labels) {
			return true, s.Reason
		}
	}
	return false, ""
}

// matches 多维度 AND：空维度不限制。
func (s Silence) matches(ruleName, team string, labels map[string]string) bool {
	if s.RulePattern != "" {
		if ok, _ := path.Match(s.RulePattern, ruleName); !ok {
			return false
		}
	}
	if s.Team != "" && s.Team != team {
		return false
	}
	if s.LabelKey != "" {
		if strings.TrimSpace(labels[s.LabelKey]) != s.LabelValue {
			return false
		}
	}
	return true
}

// Invalidate 让缓存立刻失效（建/删静默后调用）。
func (r *SilenceResolver) Invalidate() {
	r.mu.Lock()
	r.loaded = time.Time{}
	r.mu.Unlock()
}

// noteSilenced 记录「这条告警被静默跳过」。事件已经在 Ingest 开头记过了，
// 这里只留一行日志，方便排查「为什么没建单」。
func (s *Store) noteSilenced(ctx context.Context, ev AlertEvent, reason string) error {
	logx.Warnf("静默跳过建单：rule=%s team=%s fingerprint=%s reason=%s",
		ev.RuleName, ev.TeamName, ev.Fingerprint, reason)
	return nil
}
