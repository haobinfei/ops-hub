package alertengine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// 日志类规则走 Loki，指标类走 VM。两条路径的**判定语义不同**：
//
//	VM  （PromQL）：表达式自带比较（`up < 1`），结果非空即满足
//	Loki（LogQL）：不支持比较运算符，`> 10` 得由引擎自己算
//
// 所以 LogQL 规则必须带一个尾部比较条件，引擎拆出来之后：
//  1. 用前半段查 Loki
//  2. 把返回的每条 series 的值与阈值比，只留满足的
//
// 这样下游（指纹、for 状态、事件）完全不用关心数据源差异。

// condition 从表达式尾部拆出来的判定条件。
type condition struct {
	Expr      string
	Op        string
	Threshold float64
}

// qlCompareRe 拆 `<expr> <op> <number>`。
//
// 用**贪婪**的 `(.+)`：LogQL 的过滤串里会含 `|~ "panic: |fatal error: "`，
// 非贪婪会在中间的 `|` 或引号处误切。贪婪会吃满再回溯到最后一个合法比较符。
var qlCompareRe = regexp.MustCompile(
	`(?s)^(.+)\s*(>=|<=|==|!=|>|<)\s*(-?[0-9]+(?:\.[0-9]+)?(?:[eE][-+]?[0-9]+)?)\s*$`)

func parseCondition(expr string) (condition, bool) {
	m := qlCompareRe.FindStringSubmatch(strings.TrimSpace(expr))
	if m == nil {
		return condition{}, false
	}
	th, err := strconv.ParseFloat(m[3], 64)
	if err != nil {
		return condition{}, false
	}
	return condition{Expr: strings.TrimSpace(m[1]), Op: m[2], Threshold: th}, true
}

// SplitCondition 把 `<表达式> <op> <阈值>` 拆成三段，供页面画阈值线复用。
//
// 页面上的"离阈值多远""现在会不会触发"必须和引擎同一个口径——所以不复制
// 一份正则到 api 包里，而是把这层语义暴露出来。ok=false 表示表达式没有
// 尾部比较条件（VM 规则的 expr 理论上都带，纯指标查询就不带）。
func SplitCondition(expr string) (base, op string, threshold float64, ok bool) {
	c, ok := parseCondition(expr)
	if !ok {
		// 没有比较条件时也要把"查什么"还回去：页面拿它直接当查询表达式。
		return strings.TrimSpace(expr), "", 0, false
	}
	return c.Expr, c.Op, c.Threshold, true
}

func (c condition) matches(v float64) bool {
	switch c.Op {
	case ">":
		return v > c.Threshold
	case ">=":
		return v >= c.Threshold
	case "<":
		return v < c.Threshold
	case "<=":
		return v <= c.Threshold
	case "==":
		return v == c.Threshold
	case "!=":
		return v != c.Threshold
	}
	return false
}

// LokiClient 日志查询客户端。
type LokiClient struct {
	Base string // 如 http://loki.logging.svc:3100
	http *http.Client
}

func NewLokiClient(base string) *LokiClient {
	return &LokiClient{
		Base: strings.TrimRight(base, "/"),
		http: &http.Client{Timeout: 40 * time.Second},
	}
}

// Query 查 LogQL 并按阈值过滤。
//
// 用 instant query（/query）而不是 query_range：规则要的是"现在这一刻
// 过去 5 分钟里有多少条"，时间窗口由 LogQL 自己的 `[5m]` 表达。
func (c *LokiClient) Query(ctx context.Context, cond condition) ([]Sample, error) {
	u := c.Base + "/loki/api/v1/query?" + url.Values{
		"query": {cond.Expr},
		"limit": {"1000"},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("查询 Loki 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("Loki 返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析 Loki 响应失败: %w", err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("Loki 查询失败: %s", out.Error)
	}

	res := make([]Sample, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		var v float64
		if len(r.Value) == 2 {
			switch x := r.Value[1].(type) {
			case string:
				fmt.Sscanf(x, "%f", &v)
			case float64:
				v = x
			}
		}
		// 阈值比较在这一层做：Loki 不认 `> 10`，但下游需要"只返回满足的 series"
		if !cond.matches(v) {
			continue
		}
		res = append(res, Sample{Metric: r.Metric, Value: v})
	}
	return res, nil
}
