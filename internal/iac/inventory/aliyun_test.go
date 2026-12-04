package inventory

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeECS(t *testing.T) {
	raw := map[string]any{
		"TotalCount": float64(1),
		"Instances": map[string]any{
			"Instance": []any{map[string]any{
				"InstanceId": "i-1", "InstanceName": "web", "Status": "Running",
				"InstanceType": "ecs.e-c1m2.large", "ZoneId": "cn-hangzhou-h",
				"VpcAttributes": map[string]any{
					"VpcId": "vpc-1", "VSwitchId": "vsw-1",
					"PrivateIpAddress": map[string]any{"IpAddress": []any{"10.20.0.5"}},
				},
			}},
		},
	}
	items, total := normalize(Catalog[3], "cn-hangzhou", raw)
	if total != 1 || len(items) != 1 {
		t.Fatalf("总量/条数不对: %d %d", total, len(items))
	}
	it := items[0]
	if it.VSwitchID != "vsw-1" || it.VPCID != "vpc-1" {
		t.Errorf("拓扑边没抽出来: %+v", it)
	}
	if it.Attrs["private_ip"] != "10.20.0.5" {
		t.Errorf("私网 IP 不对: %v", it.Attrs["private_ip"])
	}
}

func TestCollectClassifiesPermissionDenied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"Code":"Forbidden.RAM","Message":"User not authorized to operate on the specified resource.","RequestId":"x"}`)
	}))
	defer srv.Close()

	c := &Client{AK: "ak", SK: "sk", HC: srv.Client()}
	ty := Type{Key: "vpc", API: "DescribeVpcs", Version: "2016-04-28",
		Endpoint: srv.URL, PermissionCodes: []string{"Forbidden.RAM"}}

	res := Collect(context.Background(), c, "cn-hangzhou", []Type{ty})
	if len(res.Errors) != 1 {
		t.Fatalf("应记录一条错误: %+v", res)
	}
	// 权限不足绝不能退化成「没有资源」——那会显示成一切正常
	if !res.Errors[0].Denied {
		t.Errorf("应标记为权限不足: %+v", res.Errors[0])
	}
	if len(res.Items) != 0 {
		t.Errorf("失败时不应有资源: %+v", res.Items)
	}
}

func TestCollectPaginates(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		_ = r.ParseForm()
		start := page
		// 第一页给满 50 条逼它翻页，第二页给 1 条结束
		if page == 1 {
			items := make([]string, pageSize)
			for i := range items {
				items[i] = fmt.Sprintf(`{"VpcId":"vpc-%d","VpcName":"n%d"}`, i, i)
			}
			fmt.Fprintf(w, `{"TotalCount":51,"Vpcs":{"Vpc":[%s]}}`, join(items))
			return
		}
		fmt.Fprintf(w, `{"TotalCount":51,"Vpcs":{"Vpc":[{"VpcId":"vpc-last-%d"}]}}`, start)
	}))
	defer srv.Close()

	c := &Client{AK: "ak", SK: "sk", HC: srv.Client()}
	ty := Type{Key: "vpc", API: "DescribeVpcs", Version: "2016-04-28", Endpoint: srv.URL}

	res := Collect(context.Background(), c, "cn-hangzhou", []Type{ty})
	if len(res.Items) != pageSize+1 {
		t.Fatalf("应翻页取全，实际 %d", len(res.Items))
	}
}

func join(xs []string) string {
	out := ""
	for i, x := range xs {
		if i > 0 {
			out += ","
		}
		out += x
	}
	return out
}
