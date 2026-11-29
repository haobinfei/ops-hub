package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 迁移工单：从 portal 库读，写进 core 库。
//
// 三个刻意的处理：
// 1. id 沿用原 UUID —— 外部链接、深链、告警关联都不会断
// 2. 人存 email + 名字，不存 portal 的 app_user.id（那是另一套用户 id 空间）
// 3. 业务组：portal 的 busi_group_id 是一段裸字符串，这里按需建成 core_busi_groups
//    的记录，保证外键成立；可以用 --map 把名字改成我们习惯的（serving / platform）

// importOptions 是迁移的入参，便于 dry-run 与测试。
type importOptions struct {
	Source    string            // portal 的 DSN
	DryRun    bool
	GroupMap  map[string]string // portal 组名 → core 组 id
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9_-]+`)

func normalizeGroupID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonAlnum.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if s == "" {
		return "default"
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

type portalTicket struct {
	ID, Code, Title, Description, Status, Severity, Source string
	GroupRaw, GroupName                                    string
	CreatorID, AssigneeID                                  string
	CreatedAt, UpdatedAt                                   string
	AckedAt, ResolvedAt, ClosedAt                          *string
	RootCause, Resolution, Review                          string
}

func importTickets(ctx context.Context, dst *pgxpool.Pool, opt importOptions) error {
	src, err := pgxpool.New(ctx, opt.Source)
	if err != nil {
		return fmt.Errorf("连接 portal 库: %w", err)
	}
	defer src.Close()
	if err := src.Ping(ctx); err != nil {
		return fmt.Errorf("ping portal 库: %w", err)
	}

	// 1) 人：portal 的 app_user → email/name
	people := map[string][2]string{}
	rows, err := src.Query(ctx, `SELECT id::text, coalesce(email,''), coalesce(name,'') FROM app_user`)
	if err != nil {
		return fmt.Errorf("读 app_user: %w", err)
	}
	for rows.Next() {
		var id, email, name string
		if err := rows.Scan(&id, &email, &name); err != nil {
			rows.Close()
			return err
		}
		people[id] = [2]string{email, name}
	}
	rows.Close()

	// 2) 工单
	list := []portalTicket{}
	rows, err = src.Query(ctx, `
		SELECT id::text, coalesce(code,''), title, coalesce(description,''),
		       coalesce(status,'open'), coalesce(severity,'S3'), coalesce(source,'manual'),
		       coalesce(busi_group_id,''), coalesce(busi_group_name,''),
		       coalesce(creator_id::text,''), coalesce(assignee_id::text,''),
		       to_char(created_at,'YYYY-MM-DD"T"HH24:MI:SSOF'),
		       to_char(updated_at,'YYYY-MM-DD"T"HH24:MI:SSOF'),
		       to_char(acknowledged_at,'YYYY-MM-DD"T"HH24:MI:SSOF'),
		       to_char(resolved_at,'YYYY-MM-DD"T"HH24:MI:SSOF'),
		       to_char(closed_at,'YYYY-MM-DD"T"HH24:MI:SSOF'),
		       coalesce(root_cause,''), coalesce(resolution,''), coalesce(review,'')
		FROM ticket ORDER BY created_at`)
	if err != nil {
		return fmt.Errorf("读 ticket: %w", err)
	}
	for rows.Next() {
		var t portalTicket
		if err := rows.Scan(&t.ID, &t.Code, &t.Title, &t.Description, &t.Status, &t.Severity, &t.Source,
			&t.GroupRaw, &t.GroupName, &t.CreatorID, &t.AssigneeID,
			&t.CreatedAt, &t.UpdatedAt, &t.AckedAt, &t.ResolvedAt, &t.ClosedAt,
			&t.RootCause, &t.Resolution, &t.Review); err != nil {
			rows.Close()
			return err
		}
		list = append(list, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// 3) 业务组：先算出映射，缺的补建
	groups := map[string]string{} // core 组 id → 展示名
	for _, t := range list {
		raw := strings.TrimSpace(t.GroupRaw)
		if raw == "" {
			raw = "default"
		}
		gid := normalizeGroupID(raw)
		if mapped, ok := opt.GroupMap[raw]; ok {
			gid = mapped
		}
		name := t.GroupName
		if name == "" {
			name = raw
		}
		groups[gid] = name
	}

	log.Printf("源库：%d 张工单，%d 个人，%d 个业务组", len(list), len(people), len(groups))
	for gid, name := range groups {
		log.Printf("  业务组 %-12s ← %s", gid, name)
	}
	if opt.DryRun {
		log.Print("--dry-run：只读不写")
		return nil
	}

	tx, err := dst.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for gid, name := range groups {
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_busi_groups (id, name, owner, description)
			VALUES ($1,$2,'','从 portal 迁入')
			ON CONFLICT (id) DO NOTHING`, gid, name); err != nil {
			return fmt.Errorf("建业务组 %s: %w", gid, err)
		}
	}

	inserted, updated := 0, 0
	for _, t := range list {
		raw := strings.TrimSpace(t.GroupRaw)
		if raw == "" {
			raw = "default"
		}
		gid := normalizeGroupID(raw)
		if mapped, ok := opt.GroupMap[raw]; ok {
			gid = mapped
		}
		creator := people[t.CreatorID]
		assignee := people[t.AssigneeID]

		if t.Code == "" {
			t.Code = "MIG-" + t.ID[:8]
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO core_tickets (id, code, title, description, status, severity, source,
				busi_group_id, creator_email, creator_name, assignee_email, assignee_name,
				root_cause, resolution, review, created_at, updated_at,
				acknowledged_at, resolved_at, closed_at, imported_from)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,
			        $16::timestamptz,$17::timestamptz,
			        $18::timestamptz,$19::timestamptz,$20::timestamptz,'portal')
			ON CONFLICT (id) DO UPDATE SET
				title = EXCLUDED.title, description = EXCLUDED.description,
				status = EXCLUDED.status, severity = EXCLUDED.severity,
				busi_group_id = EXCLUDED.busi_group_id, updated_at = EXCLUDED.updated_at`,
			t.ID, t.Code, t.Title, t.Description, t.Status, t.Severity, t.Source,
			gid, creator[0], creator[1], assignee[0], assignee[1],
			t.RootCause, t.Resolution, t.Review, t.CreatedAt, t.UpdatedAt,
			t.AckedAt, t.ResolvedAt, t.ClosedAt)
		if err != nil {
			return fmt.Errorf("写工单 %s: %w", t.Code, err)
		}
		if tag.RowsAffected() > 0 {
			inserted++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	log.Printf("完成：写入/更新 %d 张工单（首次迁移时等于总数 %d）", inserted, len(list))
	_ = updated
	return nil
}
