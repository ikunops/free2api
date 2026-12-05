// qoder_credit.go 调度器侧的 Qoder「每天领 100 Credits」排程。
//
// 与 WorkBuddy 的签到不同，Qoder 的每日 Credit 是「活动领取」而不是打卡：
// 活动每天 10:00（UTC+8）刷新，claim 接口幂等（已领会返回 replayed=true），
// 所以这里按天做一次即可，不需要像签到那样早晚各跑一趟。
package scheduler

import (
	"context"
	"errors"
	"log"
	"time"

	"free2api/internal/logfmt"
	"free2api/internal/upstream"
)

// qoderCreditClaimed 记录每个 Qoder 账号当天是否已处理过领取（自然日 CST）。
// 进程重启后清零：重复 claim 有上游幂等兜底（replayed=true），无副作用。
type qoderCreditState struct {
	day string
}

// RunQoderCreditNow 立即对所有 Qoder 账号执行一次每日 Credits 领取。
func (s *Scheduler) RunQoderCreditNow() {
	s.runQoderCredit(context.Background())
}

// runQoderCredit 遍历号池里的 Qoder 账号，领当天可领的 Credits。
func (s *Scheduler) runQoderCredit(ctx context.Context) {
	today := travelDay(time.Now())
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.Producer() != upstream.ProducerQoder {
			continue
		}
		if s.qoderCreditDone(st.UID, today) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		res, found, err := s.cfg.Upstream.QoderDailyCredit(ctx, a)
		if err != nil {
			log.Printf("qoder credit %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			// 认证类错误当天不再重试，避免对上游反复打失败请求；其他错误留待下次。
			var ue *upstream.Error
			if errors.As(err, &ue) && (ue.Kind == upstream.ErrSessionDead || ue.Status == 401 || ue.Status == 403) {
				s.markQoderCreditDone(st.UID, today)
			}
			continue
		}
		// 批次登记不论「今天新领」还是「回放已领」都要做：桥接历史领取、
		// 跨进程重启补账，都靠这一步把 grantId/expiresAt 记进账本。
		s.registerQoderBatch(st.UID, res)
		if found && res != nil {
			log.Printf("qoder credit %s: claimed %d credits campaign=%s replayed=%v expires=%s",
				logfmt.Label(st.UID, st.Nickname), res.Benefit.Amount, res.CampaignKey, res.Replayed, res.ExpiresAt)
		}
		// 用上游权威总额对账（含 FIFO 扣批次），让 expiring/urgent 立刻反映真实批次。
		s.refreshBalance(st.UID, a, &CheckinOutcome{UID: st.UID, Nickname: st.Nickname})
		s.markQoderCreditDone(st.UID, today)
	}
}

// registerQoderBatch 把一次领取结果落进批次账本（幂等：同 grantId 只记一次）。
// 上游只在 claim 响应里给出「这一批什么时候过期」，quota/usage 只回合并总额，
// 所以这里是 expiring/urgent 的唯一真实来源。
func (s *Scheduler) registerQoderBatch(uid string, res *upstream.QoderClaimResult) {
	if res == nil || len(res.GrantID) == 0 || res.Benefit.Amount <= 0 {
		return
	}
	exp, err := time.Parse(time.RFC3339, res.ExpiresAt)
	if err != nil || exp.IsZero() {
		return
	}
	s.cfg.Pool.AddCreditBatch(uid, res.GrantID, res.Benefit.Amount, exp)
}

// RefreshQoderBalancesNow 立即刷新所有 Qoder 账号的 credits 余额（不领活动）。
// 供启动时与 admin 手动触发：Qoder 余额不来自 WorkBuddy 签到，若不主动拉一次，
// 池里 credits 恒为 0，选号权重与「快过期优先」都不会生效。
func (s *Scheduler) RefreshQoderBalancesNow(ctx context.Context) {
	for _, st := range s.cfg.Pool.List() {
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.Producer() != upstream.ProducerQoder {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		oc := &CheckinOutcome{UID: st.UID, Nickname: st.Nickname}
		s.refreshBalance(st.UID, a, oc)
	}
}

// qoderCreditDone 该 Qoder 账号当天是否已处理过领取。
func (s *Scheduler) qoderCreditDone(uid, day string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.qoderCredit[uid].day == day
}

// markQoderCreditDone 记录该 Qoder 账号当天已处理领取。
func (s *Scheduler) markQoderCreditDone(uid, day string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.qoderCredit[uid] = qoderCreditState{day: day}
}

// QoderCreditOutcome 单个 Qoder 账号的领取结果（供 admin 面板展示）。
type QoderCreditOutcome struct {
	UID         string `json:"uid"`
	Nickname    string `json:"nickname"`
	Status      string `json:"status"` // claimed | replayed | none | skipped | error
	Amount      int64  `json:"amount,omitempty"`
	CampaignKey string `json:"campaignKey,omitempty"`
	ExpiresAt   string `json:"expiresAt,omitempty"`
	Error       string `json:"error,omitempty"`
}

// QoderCreditSummary 一次全量领取的汇总。
type QoderCreditSummary struct {
	Total   int                  `json:"total"`
	Claimed int                  `json:"claimed"`
	None    int                  `json:"none"`
	Errors  int                  `json:"errors"`
	Items   []QoderCreditOutcome `json:"items"`
}

// RunQoderCreditReport 立即执行一次全量领取并返回可读结果（admin 手动触发用）。
// 与 runQoderCredit 共用同一套上游调用，但不受「当天已处理」标记限制：
// 手动触发总是重新核对上游（claim 幂等）。
func (s *Scheduler) RunQoderCreditReport(ctx context.Context) (QoderCreditSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var out QoderCreditSummary
	for _, st := range s.cfg.Pool.List() {
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.Producer() != upstream.ProducerQoder {
			continue
		}
		out.Total++
		item := QoderCreditOutcome{UID: st.UID, Nickname: st.Nickname}
		if st.Disabled {
			item.Status = "skipped"
			item.Error = "账号已禁用"
			out.Items = append(out.Items, item)
			continue
		}
		res, found, err := s.cfg.Upstream.QoderDailyCredit(ctx, a)
		// 不论新领还是回放，都登记批次账本（grantId/expiresAt 是批次唯一来源）。
		s.registerQoderBatch(st.UID, res)
		// 用上游权威总额对账，并让 expiring/urgent 由批次重算。
		s.refreshBalance(st.UID, a, &CheckinOutcome{UID: st.UID, Nickname: st.Nickname})
		switch {
		case err != nil:
			item.Status = "error"
			item.Error = err.Error()
			out.Errors++
		case !found:
			item.Status = "none"
			out.None++
		default:
			item.Status = "claimed"
			if res != nil && res.Replayed {
				item.Status = "replayed"
			}
			if res != nil {
				item.Amount = res.Benefit.Amount
				item.CampaignKey = res.CampaignKey
				item.ExpiresAt = res.ExpiresAt
				if item.Amount == 0 {
					item.Amount = 100
				}
			}
			out.Claimed++
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}
