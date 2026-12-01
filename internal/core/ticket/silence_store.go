package ticket

// 静默的读写（页面管理用）。

import (
	"context"
	"errors"
	"time"
)

var ErrSilenceTooBroad = errors.New("静默范围太宽：规则模式或团队至少填一个")

// ListSilences 列全部静默（含已过期，前端按 Active 区分）。
func (s *Store) ListSilences(ctx context.Context) ([]Silence, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, rule_pattern, team, label_key, label_value,
		       starts_at, ends_at, reason, created_by, created_at,
		       (starts_at <= now() AND ends_at > now()) AS active
		FROM core_alert_silences
		ORDER BY (starts_at <= now() AND ends_at > now()) DESC, ends_at DESC
		LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Silence, 0, 16)
	for rows.Next() {
		var s Silence
		if err := rows.Scan(&s.ID, &s.RulePattern, &s.Team, &s.LabelKey, &s.LabelValue,
			&s.StartsAt, &s.EndsAt, &s.Reason, &s.CreatedBy, &s.CreatedAt, &s.Active); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// CreateSilence 建一条静默。至少要有 rule_pattern 或 team —— 否则等于静默一切。
func (s *Store) CreateSilence(ctx context.Context, in Silence) (string, error) {
	if in.RulePattern == "" && in.Team == "" {
		return "", ErrSilenceTooBroad
	}
	if in.EndsAt.IsZero() || !in.EndsAt.After(time.Now()) {
		return "", errors.New("结束时间必须晚于现在")
	}
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO core_alert_silences
			(rule_pattern, team, label_key, label_value, starts_at, ends_at, reason, created_by)
		VALUES ($1,$2,$3,$4, coalesce(nullif($5::timestamptz, '0001-01-01'), now()), $6, $7, $8)
		RETURNING id::text`,
		in.RulePattern, in.Team, in.LabelKey, in.LabelValue, in.StartsAt, in.EndsAt, in.Reason, in.CreatedBy).Scan(&id)
	return id, err
}

// DeleteSilence 提前解除。
func (s *Store) DeleteSilence(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM core_alert_silences WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("静默不存在")
	}
	return nil
}
