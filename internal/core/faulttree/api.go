package faulttree

import (
	"encoding/json"
	"net/http"
)

// ---------- HTTP handler（挂在 core 的 mux 上） ----------

// HandleSnapshot GET /api/v1/fault-tree —— 返回完整配置给编辑器。
func (r *Resolver) HandleSnapshot(w http.ResponseWriter, req *http.Request) {
	snap, err := r.Snapshot(req.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "查询失败"})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// HandleUpsertClass PUT /api/v1/fault-tree/classes/{id}
func (r *Resolver) HandleUpsertClass(w http.ResponseWriter, req *http.Request) {
	var c FaultClass
	if err := json.NewDecoder(req.Body).Decode(&c); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	c.ID = req.PathValue("id")
	if err := r.UpsertClass(req.Context(), c); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleUpsertEdge PUT /api/v1/fault-tree/edges
func (r *Resolver) HandleUpsertEdge(w http.ResponseWriter, req *http.Request) {
	var e Edge
	if err := json.NewDecoder(req.Body).Decode(&e); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	if e.From == "" || e.To == "" || e.From == e.To {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "from/to 必填且不能相同"})
		return
	}
	if err := r.UpsertEdge(req.Context(), e); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleDeleteEdge DELETE /api/v1/fault-tree/edges/{from}/{to}
func (r *Resolver) HandleDeleteEdge(w http.ResponseWriter, req *http.Request) {
	if err := r.DeleteEdge(req.Context(), req.PathValue("from"), req.PathValue("to")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "删除失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleUpsertRule PUT /api/v1/fault-tree/rules
func (r *Resolver) HandleUpsertRule(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Pattern string `json:"pattern"`
		Class   string `json:"class"`
		Notify  string `json:"notify"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	if body.Pattern == "" || body.Class == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "pattern/class 必填"})
		return
	}
	if err := r.UpsertRule(req.Context(), body.Pattern, body.Class, Notify(body.Notify)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleDeleteRule DELETE /api/v1/fault-tree/rules/{pattern}
func (r *Resolver) HandleDeleteRule(w http.ResponseWriter, req *http.Request) {
	if err := r.DeleteRule(req.Context(), req.PathValue("pattern")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "删除失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
