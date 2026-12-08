package core

// 交付指标（DORA 的口径，但只算现在真有数据的三项）。
//
// 数据源是 GitLab CI —— 发布单（release_order）那套还没建，
// 所以「部署」的判据只能取「tag 流水线成功」这个事件。
//
// 四指标里能算的三个：
//   发版频率    近 N 天成功的 tag 流水线数
//   变更失败率  main + tag 流水线里 failed 的占比
//   交付时长    commit 提交时间 → 流水线成功时间（不含 ArgoCD 同步）
// 算不了的一个：
//   MTTR        需要事故/故障记录，现在没有可靠的关联字段，不编造。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type gitlabClient struct {
	base  string
	token string
	hc    *http.Client
}

func newGitlabClient(base, token string) *gitlabClient {
	return &gitlabClient{
		base:  strings.TrimRight(base, "/"),
		token: token,
		hc:    &http.Client{Timeout: 20 * time.Second},
	}
}

func (g *gitlabClient) ok() bool { return g != nil && g.base != "" && g.token != "" }

func (g *gitlabClient) get(ctx context.Context, path string, out any) error {
	if !g.ok() {
		return fmt.Errorf("未配置 GITLAB_URL/GITLAB_TOKEN")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+"/api/v4"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("PRIVATE-TOKEN", g.token)
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("GitLab %s 返回 %d: %s", path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type glPipeline struct {
	ID        int    `json:"id"`
	Status    string `json:"status"`
	Ref       string `json:"ref"`
	Source    string `json:"source"`
	SHA       string `json:"sha"`
	CreatedAt string `json:"created_at"` // RFC3339
	UpdatedAt string `json:"updated_at"`
	Duration  *int   `json:"duration"`
}

type glCommit struct {
	CommittedDate string `json:"committed_date"`
}

// PipelineRow 是页面上「最近流水线」的一行。
type PipelineRow struct {
	ID       int    `json:"id"`
	Ref      string `json:"ref"`
	Status   string `json:"status"`
	Source   string `json:"source"`
	Duration int    `json:"duration_sec"`
	LeadSec  int    `json:"lead_sec"`
	At       string `json:"at"`
}

type DayPoint struct {
	Day     string `json:"day"`
	Success int    `json:"success"`
	Failed  int    `json:"failed"`
}

type DeliveryMetrics struct {
	WindowDays         int           `json:"window_days"`
	Project            string        `json:"project"`
	Releases           int           `json:"releases"`
	ReleaseFreqPerWeek float64       `json:"release_freq_per_week"`
	BuildMedianSec     int           `json:"build_median_sec"`
	LeadMedianSec      int           `json:"lead_median_sec"`
	Success            int           `json:"success"`
	Failed             int           `json:"failed"`
	Other              int           `json:"other"`
	ChangeFailureRate  float64       `json:"change_failure_rate"`
	Trend              []DayPoint    `json:"trend"`
	Recent             []PipelineRow `json:"recent"`
	GeneratedAt        string        `json:"generated_at"`
}

// deliveryCache 5 分钟，避免每开一次页面就打一串 GitLab API。
type deliveryCache struct {
	mu   sync.Mutex
	at   time.Time
	data *DeliveryMetrics
}

func (s *Server) handleEffiDelivery(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("release:read") {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		days := 7
		if v := r.URL.Query().Get("days"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 90 {
				days = n
			}
		}
		m, err := s.delivery(r.Context(), days)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "GitLab 不可用: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, m)
	})(w, r)
}

func (s *Server) delivery(ctx context.Context, days int) (*DeliveryMetrics, error) {
	s.dCache.mu.Lock()
	if s.dCache.data != nil && s.dCache.data.WindowDays == days && time.Since(s.dCache.at) < 5*time.Minute {
		d := s.dCache.data
		s.dCache.mu.Unlock()
		return d, nil
	}
	s.dCache.mu.Unlock()

	m, err := s.computeDelivery(ctx, days)
	if err != nil {
		return nil, err
	}
	s.dCache.mu.Lock()
	s.dCache.data = m
	s.dCache.at = time.Now()
	s.dCache.mu.Unlock()
	return m, nil
}

func (s *Server) computeDelivery(ctx context.Context, days int) (*DeliveryMetrics, error) {
	since := time.Now().AddDate(0, 0, -days)
	q := url.Values{}
	q.Set("per_page", "100")
	q.Set("updated_after", since.UTC().Format(time.RFC3339))
	q.Set("order_by", "updated_at")

	var pls []glPipeline
	if err := s.gl.get(ctx, fmt.Sprintf("/projects/%s/pipelines?%s", s.effiProject, q.Encode()), &pls); err != nil {
		return nil, err
	}

	m := &DeliveryMetrics{
		WindowDays: days,
		Project:    s.effiProject,
		Trend:      []DayPoint{},
		Recent:     []PipelineRow{},
		Other:      0,
	}

	// 趋势按天聚合：success / failed 两条柱
	byDay := map[string]*DayPoint{}
	var buildDurs []int
	var leadSecs []int
	var recent []PipelineRow

	for _, p := range pls {
		day := p.CreatedAt
		if len(day) >= 10 {
			day = day[:10]
		}
		d, ok := byDay[day]
		if !ok {
			d = &DayPoint{Day: day}
			byDay[day] = d
		}
		switch p.Status {
		case "success":
			m.Success++
			d.Success++
		case "failed":
			m.Failed++
			d.Failed++
		default:
			m.Other++
		}
	}

	// 只有 tag 流水线算「发版」；详情要单独取（列表不返回 duration/finished）
	for _, p := range pls {
		if !strings.HasPrefix(p.Ref, "v") {
			continue
		}
		var full glPipeline
		if err := s.gl.get(ctx, fmt.Sprintf("/projects/%s/pipelines/%d", s.effiProject, p.ID), &full); err != nil {
			continue
		}
		if full.Status == "success" {
			m.Releases++
		}
		if full.Duration != nil {
			buildDurs = append(buildDurs, *full.Duration)
		}
		lead := 0
		if full.SHA != "" {
			var c glCommit
			if err := s.gl.get(ctx, fmt.Sprintf("/projects/%s/repository/commits/%s", s.effiProject, full.SHA), &c); err == nil {
				if t0, e0 := time.Parse(time.RFC3339, c.CommittedDate); e0 == nil {
					if t1, e1 := time.Parse(time.RFC3339, full.UpdatedAt); e1 == nil {
						lead = int(t1.Sub(t0).Seconds())
						if lead > 0 {
							leadSecs = append(leadSecs, lead)
						}
					}
				}
			}
		}
		recent = append(recent, PipelineRow{
			ID: full.ID, Ref: full.Ref, Status: full.Status, Source: full.Source,
			Duration: durOf(full), LeadSec: lead, At: full.UpdatedAt,
		})
	}

	// 非 tag 的成功流水线也算构建时长样本（它们同样在跑 CI）
	for _, p := range pls {
		if strings.HasPrefix(p.Ref, "v") {
			continue
		}
		var full glPipeline
		if err := s.gl.get(ctx, fmt.Sprintf("/projects/%s/pipelines/%d", s.effiProject, p.ID), &full); err != nil {
			continue
		}
		if full.Duration != nil {
			buildDurs = append(buildDurs, *full.Duration)
		}
		if len(recent) < 12 {
			recent = append(recent, PipelineRow{
				ID: full.ID, Ref: full.Ref, Status: full.Status, Source: full.Source,
				Duration: durOf(full), At: full.UpdatedAt,
			})
		}
	}

	if total := m.Success + m.Failed; total > 0 {
		m.ChangeFailureRate = float64(m.Failed) / float64(total)
	}
	m.ReleaseFreqPerWeek = float64(m.Releases) / (float64(days) / 7.0)
	m.BuildMedianSec = median(buildDurs)
	m.LeadMedianSec = median(leadSecs)

	for _, d := range byDay {
		m.Trend = append(m.Trend, *d)
	}
	sort.Slice(m.Trend, func(i, j int) bool { return m.Trend[i].Day < m.Trend[j].Day })

	sort.Slice(recent, func(i, j int) bool { return recent[i].At > recent[j].At })
	if len(recent) > 12 {
		recent = recent[:12]
	}
	// 窗口内没有流水线时 recent 是 nil：JSON 会编码成 null，
	// 前端 `delivery.recent.length` 直接抛 "Cannot read properties of null"。
	// 响应里数组永远给 []，别让调用方猜。
	if recent == nil {
		recent = []PipelineRow{}
	}
	m.Recent = recent
	m.GeneratedAt = time.Now().Format("2006-01-02 15:04:05")
	return m, nil
}

func durOf(p glPipeline) int {
	if p.Duration == nil {
		return 0
	}
	return *p.Duration
}

func median(xs []int) int {
	if len(xs) == 0 {
		return 0
	}
	c := append([]int(nil), xs...)
	sort.Ints(c)
	return c[len(c)/2]
}
