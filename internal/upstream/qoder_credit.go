package upstream

// qoder_credit.go Qoder「每天领 100 Credits」活动领取。
//
// 协议来源：Qoder CN 桌面端 0.4.3 的 growth-page/activity-iframe 前端
// （https://g.alicdn.com/qbase/qoder/0.0.746/growth-page/activity-iframe/activity-iframe.js）。
// 桌面端主进程只做鉴权转发，实际两个请求都由它带登录态代发：
//
//	GET  {openapi}/sash/api/v1/me/campaigns                 → 活动清单
//	POST {openapi}/sash/api/v1/me/campaigns/{campaignId}/claim → 领取
//
// 领取是幂等的：已领过的 campaign 再 POST 会返回 200 + replayed=true，
// 所以定时任务重复跑不会重复发奖，也不会报错。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"free2api/internal/auth"
)

const (
	defaultQoderOpenAPIBase = "https://openapi.qoder.com.cn"

	qoderCampaignsPath = "/sash/api/v1/me/campaigns"
)

// QoderCampaign 活动清单里我们关心的字段（其余字段原样忽略）。
type QoderCampaign struct {
	CampaignID  string `json:"campaignId"`
	CampaignKey string `json:"campaignKey"`
	ActionType  string `json:"actionType"`
	ClaimStatus string `json:"claimStatus"`
	EndAt       int64  `json:"endAt"`
	Benefit     struct {
		Kind   string `json:"kind"`
		Amount int64  `json:"amount"`
	} `json:"benefit"`
}

// QoderCampaignList 活动清单响应。
type QoderCampaignList struct {
	UID          string          `json:"uid"`
	ShowCampaign bool            `json:"showCampaign"`
	Claimable    bool            `json:"claimable"`
	Campaigns    []QoderCampaign `json:"campaigns"`
}

// QoderClaimResult 领取响应。
type QoderClaimResult struct {
	GrantID  string `json:"grantId"`
	Status   string `json:"status"`
	Replayed bool   `json:"replayed"`
	Benefit  struct {
		Kind   string `json:"kind"`
		Amount int64  `json:"amount"`
	} `json:"benefit"`
	CampaignID  string `json:"campaignId"`
	CampaignKey string `json:"campaignKey"`
	ClaimedAt   string `json:"claimedAt"`
	ExpiresAt   string `json:"expiresAt"`
}

// qoderOpenAPIBase 生效的 Qoder 账户 API base（可用 Client 覆盖，测试注入 httptest）。
func (c *Client) qoderOpenAPIBase() string {
	if b := strings.TrimSpace(c.QoderOpenAPIBase); b != "" {
		return strings.TrimRight(b, "/")
	}
	return defaultQoderOpenAPIBase
}

// qoderCampaignHeaders Qoder 账户接口的鉴权头：Bearer accessToken + COSY 机器标识。
// 与聊天网关不同，账户接口不需要 COSY 签名信封，但必须带 machine 身份。
func (c *Client) qoderCampaignHeaders(a *auth.Auth) map[string]string {
	mid := strings.TrimSpace(a.QoderMachineID())
	h := map[string]string{
		"Authorization":      "Bearer " + strings.TrimSpace(a.AccessTokenValue()),
		"Accept":             "application/json",
		"User-Agent":         "Qoder",
		"Cosy-ClientType":    "10",
		"Cosy-Version":       qoderCosyVersion,
		"Cosy-MachineId":     mid,
		"Cosy-MachineToken":  mid,
		"Cosy-MachineType":   "5",
		"Cosy-MachineOS":     qoderMachineOS(),
		"Cosy-Business-Product": "app",
		"Cosy-Business-Type":    "agent",
	}
	return h
}

// qoderCampaignJSON 发一个带鉴权的 Qoder 账户请求并解 JSON。
func (c *Client) qoderCampaignJSON(ctx context.Context, a *auth.Auth, method, url string) ([]byte, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range c.qoderCampaignHeaders(a) {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return raw, resp.StatusCode, &Error{
			Kind:   classifyQoder(resp.StatusCode, string(raw)),
			Status: resp.StatusCode,
			Msg:    truncate(string(raw), 200),
		}
	}
	return raw, resp.StatusCode, nil
}

// QoderCampaigns 拉取当前账号的活动清单。
func (c *Client) QoderCampaigns(ctx context.Context, a *auth.Auth) (*QoderCampaignList, error) {
	url := c.qoderOpenAPIBase() + qoderCampaignsPath
	raw, _, err := c.qoderCampaignJSON(ctx, a, http.MethodGet, url)
	if err != nil {
		return nil, err
	}
	var out QoderCampaignList
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("qoder campaigns: 解析失败: %w", err)
	}
	return &out, nil
}

// QoderClaimCampaign 领取指定活动。已领过时上游返回 replayed=true，仍视为成功。
func (c *Client) QoderClaimCampaign(ctx context.Context, a *auth.Auth, campaignID string) (*QoderClaimResult, error) {
	campaignID = strings.TrimSpace(campaignID)
	if campaignID == "" {
		return nil, fmt.Errorf("qoder claim: campaignId 为空")
	}
	url := c.qoderOpenAPIBase() + qoderCampaignsPath + "/" + campaignID + "/claim"
	raw, _, err := c.qoderCampaignJSON(ctx, a, http.MethodPost, url)
	if err != nil {
		return nil, err
	}
	var out QoderClaimResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("qoder claim: 解析失败: %w", err)
	}
	return &out, nil
}

// QoderDailyCredit 一次「每天领 100 Credits」的完整动作：
// 找到 actionType=CLAIM_BENEFIT 且 claimStatus=CLAIMABLE 的活动并领取。
// 返回 (领取结果, 是否找到可领活动, error)。
// 没有可领活动不是错误（可能已领、活动未开始或当天没有活动）。
func (c *Client) QoderDailyCredit(ctx context.Context, a *auth.Auth) (*QoderClaimResult, bool, error) {
	list, err := c.QoderCampaigns(ctx, a)
	if err != nil {
		return nil, false, err
	}
	now := time.Now().Unix()
	for _, cp := range list.Campaigns {
		if !strings.EqualFold(strings.TrimSpace(cp.ActionType), "CLAIM_BENEFIT") {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(cp.ClaimStatus), "CLAIMABLE") {
			continue
		}
		// endAt 已过期的不碰（上游通常也会拒绝，但不必浪费一次写请求）。
		if cp.EndAt > 0 && cp.EndAt < now {
			continue
		}
		res, cerr := c.QoderClaimCampaign(ctx, a, cp.CampaignID)
		return res, true, cerr
	}
	// 没有 CLAIMABLE 时，如果当天已经领过，再 POST 一次拿幂等重放结果。
	// 上游对同一 campaign 的重复 claim 返回 replayed=true 且**带完整**
	// grantId/amount/expiresAt（实测），这是补登记批次账本所需的全部字段；
	// claim 本身幂等，不会重复发奖。found 仍返回 false——调用方据此知道
	// 「今天没有新额度到账」，但仍可用 res 补账。
	for _, cp := range list.Campaigns {
		if !strings.EqualFold(strings.TrimSpace(cp.ActionType), "CLAIM_BENEFIT") {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(cp.ClaimStatus), "CLAIMED") {
			continue
		}
		replay, rerr := c.QoderClaimCampaign(ctx, a, cp.CampaignID)
		return replay, false, rerr
	}
	return nil, false, nil
}
// QoderQuota Qoder 账户额度/积分用量（/api/v2/quota/usage）。
type QoderQuota struct {
	UserID      string  `json:"userId"`
	UserType    string  `json:"userType"`
	UsageType   string  `json:"usageType"`
	IsExceeded  bool    `json:"isQuotaExceeded"`
	ExpiresAtMs int64   `json:"expiresAt"`
	UserQuota   struct {
		Total     float64 `json:"total"`
		Used      float64 `json:"used"`
		Remaining float64 `json:"remaining"`
		Unit      string  `json:"unit"`
	} `json:"userQuota"`
	AddOnQuota struct {
		Total     float64 `json:"total"`
		Used      float64 `json:"used"`
		Remaining float64 `json:"remaining"`
		Unit      string  `json:"unit"`
	} `json:"addOnQuota"`
}

// Remaining 返回可花费的 Qoder credits（订阅额度 + 加油包）。
// 两者单位都是 credits，直接相加；total 为 0 时按 remaining 兜底。
func (q QoderQuota) Remaining() int64 {
	v := q.UserQuota.Remaining + q.AddOnQuota.Remaining
	if v <= 0 {
		return 0
	}
	return int64(v)
}

// ExpiresAt 返回额度到期时间（毫秒时间戳；0/超远未来 = 无到期）。
func (q QoderQuota) ExpiresAt() time.Time {
	if q.ExpiresAtMs <= 0 {
		return time.Time{}
	}
	// 上游对无到期额度下发 253402214400000（9999-12-31），按「无到期」处理。
	t := time.UnixMilli(q.ExpiresAtMs)
	if t.Year() >= 9999 {
		return time.Time{}
	}
	return t
}

// QoderQuotaUsage 查询 Qoder 账号当前 credits 余额（供选号权重与余额展示）。
func (c *Client) QoderQuotaUsage(ctx context.Context, a *auth.Auth) (*QoderQuota, error) {
	url := c.qoderOpenAPIBase() + "/api/v2/quota/usage"
	raw, _, err := c.qoderCampaignJSON(ctx, a, http.MethodGet, url)
	if err != nil {
		return nil, err
	}
	var out QoderQuota
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("qoder quota: 解析失败: %w", err)
	}
	return &out, nil
}
