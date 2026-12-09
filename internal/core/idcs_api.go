package core

// 机房字典的增删改查。
//
// 存在的理由和负责人下拉一样：自由文本迟早写出两个「同一个机房」。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// IDC 一个机房。
type IDC struct {
	Name     string `json:"name"`
	Location string `json:"location"`
	Note     string `json:"note"`
	// Servers 有多少台服务器登记在这个机房（列表里给个"在用"提示，
	// 删之前能看出来会影响谁）。
	Servers int `json:"servers"`
}

func (s *Server) listIDCs(ctx context.Context) ([]IDC, error) {
	rows, err := s.db.Query(ctx, `
		SELECT i.name, i.location, i.note,
		       (SELECT count(*) FROM core_servers sv WHERE btrim(sv.idc) = i.name) AS servers
		FROM core_idcs i ORDER BY i.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]IDC, 0, 16)
	for rows.Next() {
		var x IDC
		if err := rows.Scan(&x.Name, &x.Location, &x.Note, &x.Servers); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// handleListIDCs GET /api/v1/assets/idcs
func (s *Server) handleListIDCs(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		list, err := s.listIDCs(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询机房失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		writeJSON(w, http.StatusOK, map[string]any{"idcs": list})
	})(w, r)
}

// handleUpsertIDC PUT /api/v1/assets/idcs/{name}
func (s *Server) handleUpsertIDC(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		name := strings.TrimSpace(r.PathValue("name"))
		if name == "" {
			writeErr(w, http.StatusBadRequest, "机房名必填")
			return
		}
		var body struct {
			Location string `json:"location"`
			Note     string `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		_, err := s.db.Exec(r.Context(), `
			INSERT INTO core_idcs (name, location, note) VALUES ($1,$2,$3)
			ON CONFLICT (name) DO UPDATE SET
				location=$2, note=$3, updated_at=now()`,
			name, strings.TrimSpace(body.Location), strings.TrimSpace(body.Note))
		if err != nil {
			logx.Ctx(r.Context()).Error("保存机房失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "idc.upsert", "idc", name, nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

// handleDeleteIDC DELETE /api/v1/assets/idcs/{name}
//
// 还有服务器在用就拒绝 —— 直接删会让那些机器的机房变成查不到的值。
func (s *Server) handleDeleteIDC(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		name := r.PathValue("name")
		var used int
		if err := s.db.QueryRow(r.Context(),
			`SELECT count(*) FROM core_servers WHERE btrim(idc) = $1`, name).Scan(&used); err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		if used > 0 {
			writeErr(w, http.StatusConflict,
				fmt.Sprintf("还有 %d 台服务器登记在这个机房，先改掉再删", used))
			return
		}
		if _, err := s.db.Exec(r.Context(), `DELETE FROM core_idcs WHERE name=$1`, name); err != nil {
			writeErr(w, http.StatusInternalServerError, "删除失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "idc.delete", "idc", name, nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}
