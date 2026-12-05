package upstream

// qoder_credit_test.go 锁定 Qoder 每日 Credits 领取的两条协议事实：
//  1. 领取端点必须是 POST /sash/api/v1/me/campaigns/{campaignId}/claim；
//  2. 已领（replayed=true）必须被当作成功，不能当失败重试。
//
// 这两点任何一处漂移都会让「每天 100 Credits」静默失效（活动每天换 ID，
// 失败时只体现在日志里），所以用 httptest 固定请求形状。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"free2api/internal/auth"
)

func qoderCreditTestAuth() *auth.Auth {
	a := &auth.Auth{
		AccessToken: "dt-test",
		UID:         "qoder-test",
		Nickname:    "tester",
	}
	a.SetQoderMachineID("machine-test")
	return a
}

func TestQoderDailyCreditClaimsClaimableBenefit(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotMachine string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sash/api/v1/me/campaigns":
			gotAuth = r.Header.Get("Authorization")
			gotMachine = r.Header.Get("Cosy-MachineId")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"showCampaign":true,"claimable":true,"campaigns":[
				{"campaignId":"c-view","actionType":"VIEW_DETAILS","claimStatus":"CLAIMABLE"},
				{"campaignId":"c-credit","campaignKey":"act-daily","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE","benefit":{"kind":"CREDITS","amount":100}}
			]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claim"):
			gotMethod, gotPath = r.Method, r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"CLAIMED","campaignId":"c-credit","campaignKey":"act-daily","benefit":{"kind":"CREDITS","amount":100}}`))
		default:
			t.Errorf("意外请求 %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New()
	c.QoderOpenAPIBase = srv.URL
	res, found, err := c.QoderDailyCredit(context.Background(), qoderCreditTestAuth())
	if err != nil {
		t.Fatalf("QoderDailyCredit: %v", err)
	}
	if !found || res == nil {
		t.Fatalf("应找到并领取可领活动，found=%v res=%v", found, res)
	}
	if gotMethod != http.MethodPost || gotPath != "/sash/api/v1/me/campaigns/c-credit/claim" {
		t.Errorf("领取请求 = %s %s，want POST /sash/api/v1/me/campaigns/c-credit/claim", gotMethod, gotPath)
	}
	if gotAuth != "Bearer dt-test" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotMachine != "machine-test" {
		t.Errorf("Cosy-MachineId = %q", gotMachine)
	}
	if res.Benefit.Amount != 100 || res.CampaignKey != "act-daily" {
		t.Errorf("结果异常: %+v", res)
	}
}

func TestQoderDailyCreditNoClaimable(t *testing.T) {
	// 已领（CLAIMED）时的契约：
	//   - 绝不能再发一次"新领取"（found 必须为 false，调用方据此知道没有新额度）；
	//   - 但允许一次幂等 replay POST，用于拿回 grantId/expiresAt 补登记批次账本
	//     （上游对同一 campaign 的重复 claim 返回 replayed=true，不发第二份奖励）。
	var posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"showCampaign":true,"claimable":false,"campaigns":[{"campaignId":"c1","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMED"}]}`))
			return
		}
		posts++
		_, _ = w.Write([]byte(`{"grantId":"g1","status":"CLAIMED","replayed":true,"campaignId":"c1","benefit":{"kind":"CREDITS","amount":100},"expiresAt":"2099-01-01T00:00:00Z"}`))
	}))
	defer srv.Close()

	c := New()
	c.QoderOpenAPIBase = srv.URL
	res, found, err := c.QoderDailyCredit(context.Background(), qoderCreditTestAuth())
	if err != nil {
		t.Fatalf("QoderDailyCredit: %v", err)
	}
	if found {
		t.Fatalf("已领取不应报告 found=true（那代表今天有新额度到账）")
	}
	if posts > 1 {
		t.Fatalf("应最多 1 次幂等 replay，实际 %d 次", posts)
	}
	if res == nil || len(res.GrantID) == 0 || res.Benefit.Amount != 100 {
		t.Fatalf("回放结果应带 grantId/amount 供补账: %+v", res)
	}
}

func TestQoderDailyCreditReplayedIsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"campaigns":[{"campaignId":"c1","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE","benefit":{"kind":"CREDITS","amount":100}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"CLAIMED","replayed":true,"benefit":{"kind":"CREDITS","amount":100}}`))
	}))
	defer srv.Close()

	c := New()
	c.QoderOpenAPIBase = srv.URL
	res, found, err := c.QoderDailyCredit(context.Background(), qoderCreditTestAuth())
	if err != nil || !found || res == nil {
		t.Fatalf("replayed 应视为成功: err=%v found=%v res=%v", err, found, res)
	}
	if !res.Replayed {
		t.Errorf("应标记 replayed=true")
	}
}
