package inventory

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Item 是归一化之后的一条云端资源。
//
// 只保留拓扑要用的字段：跨资源连边靠 id（VPCID / VSwitchID），
// 其余塞进 Attrs 供界面展示，避免为每个类型都加列。
type Item struct {
	Type      string
	ID        string
	Name      string
	Region    string
	Status    string
	VPCID     string
	VSwitchID string
	Attrs     map[string]any
}

// TypeError 表示某一类资源采集失败。
//
// 必须和「没有资源」区分开：权限不足时阿里云返回 Forbidden.*，
// 若当空列表处理，界面会显示"这个账号很干净"。
type TypeError struct {
	Type    string
	Code    string
	Message string
	Denied  bool
}

func (e TypeError) Error() string {
	if e.Denied {
		return fmt.Sprintf("%s: 权限不足（%s）", e.Type, e.Code)
	}
	return fmt.Sprintf("%s: %s %s", e.Type, e.Code, e.Message)
}

// Result 是一次采集的结果。
type Result struct {
	Items  []Item
	Errors []TypeError
	At     time.Time
}

// Client 是阿里云 RPC 风格接口的最小客户端（ECS/VPC 都是这套签名）。
// 不引入 SDK：这四类接口的签名完全一致，多一个依赖就是多几十 MB 镜像。
type Client struct {
	AK       string
	SK       string
	Token    string
	Endpoint string
	HC       *http.Client
}

func NewClient(ak, sk, token string) *Client {
	return &Client{AK: ak, SK: sk, Token: token, HC: &http.Client{Timeout: 20 * time.Second}}
}

// Get 发一次 RPC 请求并返回解析后的 JSON。
func (c *Client) Get(ctx context.Context, endpoint, version, action, region string, params map[string]string) (map[string]any, error) {
	p := map[string]string{
		"AccessKeyId":      c.AK,
		"Action":           action,
		"Format":           "JSON",
		"RegionId":         region,
		"SignatureMethod":  "HMAC-SHA1",
		"SignatureNonce":   fmt.Sprintf("%d", time.Now().UnixNano()),
		"SignatureVersion": "1.0",
		"Timestamp":        time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		"Version":          version,
	}
	if c.Token != "" {
		p["SecurityToken"] = c.Token
	}
	for k, v := range params {
		p[k] = v
	}

	q := canonical(p)
	sig := sign(c.SK, q)
	u := endpoint + "/?Signature=" + esc(sig) + "&" + q

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HC.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))

	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析响应失败（HTTP %d）: %s", resp.StatusCode, trunc(string(body), 200))
	}
	if resp.StatusCode != http.StatusOK {
		code, _ := out["Code"].(string)
		msg, _ := out["Message"].(string)
		return nil, &apiError{Code: code, Message: msg, HTTP: resp.StatusCode}
	}
	return out, nil
}

type apiError struct {
	Code    string
	Message string
	HTTP    int
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s %s", e.HTTP, e.Code, e.Message) }

func canonical(p map[string]string) string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, esc(k)+"="+esc(p[k]))
	}
	return strings.Join(parts, "&")
}

func sign(secret, canonicalQuery string) string {
	h := hmac.New(sha1.New, []byte(secret+"&"))
	h.Write([]byte("GET&%2F&" + esc(canonicalQuery)))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func esc(s string) string {
	e := url.QueryEscape(s)
	e = strings.ReplaceAll(e, "+", "%20")
	e = strings.ReplaceAll(e, "*", "%2A")
	return strings.ReplaceAll(e, "%7E", "~")
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Collect 按类型采集。单个类型失败只记录，不中断其它类型。
func Collect(ctx context.Context, c *Client, region string, types []Type) Result {
	res := Result{At: time.Now()}
	for _, t := range types {
		items, err := collectOne(ctx, c, region, t)
		if err == nil && t.Key == "security_group" {
			enrichSGRules(ctx, c, region, items)
		}
		if err != nil {
			te := TypeError{Type: t.Key, Message: err.Error()}
			if ae, ok := err.(*apiError); ok {
				te.Code, te.Message = ae.Code, ae.Message
				for _, pc := range t.PermissionCodes {
					if ae.Code == pc {
						te.Denied = true
					}
				}
			}
			res.Errors = append(res.Errors, te)
			continue
		}
		res.Items = append(res.Items, items...)
	}
	return res
}

const pageSize = 50
const maxPages = 40 // 单类型单区域最多 2000 条，超出说明范围没收敛，宁可截断也不打爆 API

func collectOne(ctx context.Context, c *Client, region string, t Type) ([]Item, error) {
	var out []Item
	for page := 1; page <= maxPages; page++ {
		params := map[string]string{
			"RegionId":   region,
			"PageNumber": fmt.Sprintf("%d", page),
			"PageSize":   fmt.Sprintf("%d", pageSize),
		}
		raw, err := c.Get(ctx, t.Endpoint, t.Version, t.API, region, params)
		if err != nil {
			return nil, err
		}
		items, total := normalize(t, region, raw)
		out = append(out, items...)
		if len(items) < pageSize || len(out) >= total {
			break
		}
	}
	return out, nil
}

// normalize 把各家的响应形状抹平成 Item。
// 每个类型的字段名都不一样，这是唯一需要逐个看文档的地方。
func normalize(t Type, region string, raw map[string]any) ([]Item, int) {
	switch t.Key {
	case "vpc":
		list, _ := dig(raw, "Vpcs", "Vpc").([]any)
		out := make([]Item, 0, len(list))
		for _, x := range list {
			m, _ := x.(map[string]any)
			out = append(out, Item{
				Type: t.Key, ID: str(m["VpcId"]), Name: str(m["VpcName"]), Region: region,
				Status: str(m["Status"]), VPCID: str(m["VpcId"]),
				Attrs: map[string]any{"cidr": m["CidrBlock"], "status": m["Status"]},
			})
		}
		return out, totalOf(raw, "Vpcs")

	case "vswitch":
		list, _ := dig(raw, "VSwitches", "VSwitch").([]any)
		out := make([]Item, 0, len(list))
		for _, x := range list {
			m, _ := x.(map[string]any)
			out = append(out, Item{
				Type: t.Key, ID: str(m["VSwitchId"]), Name: str(m["VSwitchName"]), Region: region,
				Status: str(m["Status"]), VPCID: str(m["VpcId"]), VSwitchID: str(m["VSwitchId"]),
				Attrs: map[string]any{"cidr": m["CidrBlock"], "zone": m["ZoneId"]},
			})
		}
		return out, totalOf(raw, "VSwitches")

	case "security_group":
		list, _ := dig(raw, "SecurityGroups", "SecurityGroup").([]any)
		out := make([]Item, 0, len(list))
		for _, x := range list {
			m, _ := x.(map[string]any)
			out = append(out, Item{
				Type: t.Key, ID: str(m["SecurityGroupId"]), Name: str(m["SecurityGroupName"]), Region: region,
				VPCID: str(m["VpcId"]),
				Attrs: map[string]any{"description": m["Description"]},
			})
		}
		return out, totalOf(raw, "SecurityGroups")

	case "ecs":
		list, _ := dig(raw, "Instances", "Instance").([]any)
		out := make([]Item, 0, len(list))
		for _, x := range list {
			m, _ := x.(map[string]any)
			vpc, _ := m["VpcAttributes"].(map[string]any)
			out = append(out, Item{
				Type: t.Key, ID: str(m["InstanceId"]), Name: str(m["InstanceName"]), Region: region,
				Status: str(m["Status"]),
				VPCID:  str(vpc["VpcId"]),
				// vSwitch 是拓扑的关键边：ECS 挂在交换机下才画得出网络层级
				VSwitchID: str(vpc["VSwitchId"]),
				Attrs: map[string]any{
					// 安全组归属：拓扑上「这台机器在哪个安全组里」全靠它
					"security_group_ids": dig(m, "SecurityGroupIds", "SecurityGroupId"),
					"instance_type":      m["InstanceType"],
					"charge_type":        m["InstanceChargeType"],
					"spot_strategy":      m["SpotStrategy"],
					"zone":               m["ZoneId"],
					"private_ip":         firstIP(vpc["PrivateIpAddress"]),
				},
			})
		}
		return out, totalOf(raw, "Instances")
	}
	return nil, 0
}

func dig(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

// totalOf 取 TotalCount。位置不统一：VPC 系列放在 <Parent>.TotalCount，
// ECS 放在根上。猜错会导致翻页提前结束（只拿到第一页，看起来"就这么点资源"）。
func totalOf(raw map[string]any, parent string) int {
	if n, ok := dig(raw, parent, "TotalCount").(float64); ok {
		return int(n)
	}
	if n, ok := raw["TotalCount"].(float64); ok {
		return int(n)
	}
	return 0
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func firstIP(v any) string {
	m, _ := v.(map[string]any)
	list, _ := m["IpAddress"].([]any)
	if len(list) > 0 {
		return str(list[0])
	}
	return ""
}

// enrichSGRules 给每个安全组补上入站/出站规则。
//
// 规则不在 DescribeSecurityGroups 里，必须逐个调 DescribeSecurityGroupAttribute。
// 这是一类 N+1 调用：安全组越多越慢，所以设了上限；超出的安全组只是没有规则明细，
// 不影响它作为一个节点出现在拓扑上。
func enrichSGRules(ctx context.Context, c *Client, region string, items []Item) {
	const maxSG = 50
	for i := range items {
		if i >= maxSG {
			break
		}
		rules, err := sgRules(ctx, c, region, items[i].ID)
		if err != nil {
			continue // 单个安全组取不到规则不该让整类采集失败
		}
		if items[i].Attrs == nil {
			items[i].Attrs = map[string]any{}
		}
		items[i].Attrs["rules"] = rules
	}
}

func sgRules(ctx context.Context, c *Client, region, sgID string) ([]map[string]any, error) {
	raw, err := c.Get(ctx, "https://ecs.aliyuncs.com", "2014-05-26", "DescribeSecurityGroupAttribute",
		region, map[string]string{"SecurityGroupId": sgID})
	if err != nil {
		return nil, err
	}
	list, _ := dig(raw, "Permissions", "Permission").([]any)
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		m, _ := x.(map[string]any)
		out = append(out, map[string]any{
			// 统一小写：云侧返回 "Accept"/"Ingress"，前端按大小写比较会误判成"拒绝"
			"direction":   strings.ToLower(str(m["Direction"])),
			"policy":      strings.ToLower(str(m["Policy"])),
			"ip_protocol": str(m["IpProtocol"]),
			"port_range":  str(m["PortRange"]),
			"source":      str(m["SourceCidrIp"]),
			"dest":        str(m["DestCidrIp"]),
			"priority":    m["Priority"],
			"nic_type":    str(m["NicType"]),
			"description": str(m["Description"]),
		})
	}
	return out, nil
}
