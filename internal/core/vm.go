package core

// 一个最小的 VictoriaMetrics 查询客户端。
//
// 只为效能页服务：拿 app 维度的内存/CPU/重启/Pod 数。
// 不走 promql 客户端库，是因为只需要「跑一条表达式、拿回若干样本」这一件事，
// 引一个依赖反而要多维护一层语义。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type vmSample struct {
	Metric map[string]string
	Value  float64
}

type vmClient struct {
	base string
	hc   *http.Client
}

func newVMClient(base string) *vmClient {
	return &vmClient{
		base: strings.TrimRight(base, "/"),
		hc:   &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *vmClient) ok() bool { return c != nil && c.base != "" }

// query 执行一条 instant query。
func (c *vmClient) query(ctx context.Context, expr string) ([]vmSample, error) {
	if !c.ok() {
		return nil, fmt.Errorf("未配置 VICTORIAMETRICS_URL")
	}
	u := c.base + "/api/v1/query?query=" + url.QueryEscape(expr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("VM 返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var out struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("VM 查询失败: %s", out.Status)
	}

	samples := make([]vmSample, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		if len(r.Value) != 2 {
			continue
		}
		s, ok := r.Value[1].(string)
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			continue
		}
		samples = append(samples, vmSample{Metric: r.Metric, Value: f})
	}
	return samples, nil
}
