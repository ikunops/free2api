// 选号：Pick 簇（healthy 加权 Top5 短名单 + 加权随机 + 全冷却兜底 + 在途占满过滤）。
// 权重口径按模型分两支：收费模型走 weightOf（余额三因子 + 快过期硬分层），
// 零积分模型走 weightOfFree（只看闲置补偿）——见 pick 的 freeModel 参数。
package pool

import (
	"log"
	"math"
	"math/rand/v2"
	"sort"
	"time"

	"free2api/internal/auth"
	"free2api/internal/logfmt"
)

// Pick 单一选号入口（无请求级轮换、无 realm 过滤，模型感知）。
// DeptestOnly: 全库仅 pool 包测试引用；生产选号全走 PickExcludingForRealm /
// PickByUIDForModel。保留是因为测试需要无轮换/无 realm 的最小选号原语；
// 迁 export_test.go 不可行——export_test 对包外不可见，而本方法的语义文档
// （挑选策略全文）对生产簇（pick 私有实现）仍有维护参考价值。
// 挑选策略：healthy 账号中按权重取前 5 名，再在 Top5 内按同一权重加权随机抽签，
// 意图是打散热点，避免永远打同一个账号。
// model 非空时启用 6004 模型级冷却豁免（healthyForModel）；空则等价账号级 healthy。
// 需要请求级轮换（tried）或分池（realm）时用 PickExcludingForRealm。
func (p *Pool) Pick(model string) *auth.Auth {
	return p.pick(nil, model, "", "", false)
}

// pick 在 healthy 候选集中按权重加权随机选出账号，并记录 lastUsed（防并发撞号）。
// 候选集是 top5 近似：先按权重（weightOf / weightOfFree，见 freeModel）降序取前 5（credits 只是权重的一个因子，
// 闲置补偿与成功率同样决定谁进短名单），再在 top5 内做防撞号过滤。
// 并发防雪崩：跳过 lastUsed 距今 < minPickGap 的账号（除非 top5 全部刚被用过，
// 此时退回最近最少使用 LRU 账号），迫使高并发请求发散，而不是全部撞同一高分账号。
// minPickGap=0（测试用）时过滤恒通过，退化为纯加权随机。
// reqModel 非空时把健康口径换成 healthyForModel（6004 模型豁免生效；PickExcluding 传 ""）。
// realm 非空时候选过滤叠加 Realm()==realm 谓词（分池选号域；PickExcluding 传 ""）。
// freeModel 报告 reqModel 是否为「零积分」模型（口径见 upstream.ModelInfo.Free）。
// 为真时跳过成本分层，并把余额/快过期两项从权重里拿掉——免费模型的调用不扣积分，
// 按余额加权只会把流量堆到余额高的号上白耗它的上游限额（详见 weightOfFree）。
// 注意：模型豁免只进 normal 选号（候选 healthy 判定）；全冷却兜底不参与模型豁免——
// 兜底本来就是在"无任何 direct 可用"时的降级，切模型可用性已在 normal 阶段体现。
func (p *Pool) pick(tried map[string]bool, reqModel, realm, producer string, freeModel bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	// 惰性清理过期的 6004 模型级冷却与成本台账（两者的 map 都不无限膨胀；
	// status 只读遍历天然跳过过期项，但内存条目必须在此真正删除）。
	for _, e := range p.byUID {
		e.pruneExpiredModelCooldowns(now)
		e.pruneExpiredModelCosts(now)
	}
	realmOK := func(e *entry) bool { return realm == "" || e.a.Realm() == realm }
	healthyOf := func(e *entry) bool { return realmOK(e) && e.healthy(now) }
	if reqModel != "" {
		healthyOf = func(e *entry) bool { return realmOK(e) && e.healthyForModel(now, reqModel) }
	}
	var cands []*entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !healthyOf(e) {
			continue
		}
		if !servableProducer(p.producerFor(uid)) {
			continue // 生产者过滤：没有上游反代实现的号不接对话流量（见 servableProducer）
		}
		if !p.producerMatch(uid, producer) {
			continue // 生产者维度过滤：请求指定了客户端时只在该客户端的号池里选
		}
		if p.inFlightFull(e) {
			continue // 在途占满：跳过（max=0 不限时不触发）
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		// 全冷却兜底：无 healthy 候选时，从冷却账号里选 until 最早到期的一个
		// （熔断/冷却共用 expiry 口径，取较早截止者）。禁用的账号永不参与兜底。
		return p.pickEarliestExpiryLocked(tried, now, realm, producer)
	}
	// F2A 自有凭证优先：只要还有非借用的 healthy 候选（f2a 自有/导入/其它生产者），
	// 就先把 wb-switch 只读借来的号排后；自有号全部冷却/失效时才轮到借用号。
	if len(cands) > 1 {
		hasOwned := false
		for _, e := range cands {
			if e.a.CredentialOwner() != "wb-switch" {
				hasOwned = true
				break
			}
		}
		if hasOwned {
			kept := cands[:0]
			for _, e := range cands {
				if e.a.CredentialOwner() != "wb-switch" {
					kept = append(kept, e)
				}
			}
			cands = kept
		}
	}
	// top5 短名单按权重降序截断（而非 credits 单纯降序）：否则闲置补偿
	// 根本进不了短名单决策，低 credits 但久置的账号会永远排不进 top5。
	// maxCredits 统一用**全集口径**（tier 过滤前的全部 healthy 候选）：截断排序与
	// 抽签权重共享同一基准，两个阶段权重可比（旧实现 pickWeighted 在 eligible 子集
	// 上重取 max，全集最大 credits 号被 minPickGap 挤出后子集 max 偏小，剩余号的
	// credits 比例整体膨胀 k=全集max/子集max，credits 项相对 idle/success 被放大）。
	var maxCredits int64
	for _, e := range cands {
		if e.credits > maxCredits {
			maxCredits = e.credits
		}
	}
	// 权重与成本分层**各算一次、全程复用**（weighted 结构体定义见包级注释）：
	// weightOf 每候选一次（预计算存入 ws.w），costTier/modelCostOf 同样每候选一次
	// （存入 ws.tier/ws.cost1k）——sort 比较器与 pickWeighted 都只读缓存字段，
	// 不再现算。比较器内现算会翻成 O(n log n) 次冗余浮点/map 查找（46 账号约
	// 500 次比较），旧实现在此翻过车。
	// 成本分层：reqModel 非空时，按该模型的实测扣费把候选分层，只保留最优层。
	//   0 = 已实测免费（限免期/夜间免费的号，最强偏好）
	//   1 = 无观测（含观测过期）
	//   2 = 已实测收费
	// 为什么"无观测"排在"已实测收费"之前：新号的限免状态只能靠实测发现，
	// 若已知收费的号恒压过未知号，那台免费的号永远轮不到，也就永远学不到。
	// 为什么用硬过滤而非仅排序：pickWeighted 会在候选内加权随机，只排序的话
	// 收费号仍有机会抽中，达不到"优先免费"的语义。
	costTier := func(e *entry) (int, float64) {
		mc, ok := e.modelCostOf(reqModel, now)
		if !ok {
			return 1, 0
		}
		if mc.CostPer1k <= 0 {
			return 0, 0
		}
		return 2, mc.CostPer1k
	}
	bestTier := 2
	hasTier1 := false
	explored := false // 本次 pick 是否切了探索层（事件日志在选中号确定后打）
	for _, e := range cands {
		if ti, _ := costTier(e); ti < bestTier {
			bestTier = ti
		}
	}
	// 条件探索（issue #136 方案 a′，语义契约七条见设计报告 §2.1）：tier 0 垄断层
	// 存在（bestTier==0 且 reqModel 非空）且候选含 tier 1（冻结存在）且距上次
	// 探索 ≥ 窗口（零值 timer=从未探索→首次满足即探）时，本次 pick 生效层切
	// tier 1-only——探索=搭车改道，把一个既有真实用户请求改道给未知号（零新增
	// 上游请求；IP 维度零增量，WAF 友好）。成功 → NoteModelCost 首观测 → 毕业
	// （tier 0/2，下一轮 pick 立即生效）；失败 → 既有错误策略照常，无探测风暴。
	// hasTier1 复用本循环上方 costTier 的预计算口径（每候选一次的契约不变）——
	// 下方 ws 构建循环顺带置位，不在判定处再算一遍。timer 同锁写入：并发 pick
	// 串行进入写锁，只有一个进入者能通过窗口判定（天然防重复探索）。
	// key = realm + "\x1f" + reqModel：同模型名可跨域，探索节奏按 (域, 模型)
	// 独立；realm==""（Pick 老语义）单独成键。
	if !freeModel && p.costExploreInterval > 0 && bestTier == 0 && reqModel != "" {
		for _, e := range cands {
			if ti, _ := costTier(e); ti == 1 {
				hasTier1 = true
				break
			}
		}
		key := realm + "\x1f" + reqModel
		if hasTier1 && now.Sub(p.exploreLast[key]) >= p.costExploreInterval {
			p.exploreLast[key] = now
			p.costExploreEvents++
			bestTier = 1
			explored = true
		}
	}
	ws := make([]weighted, 0, len(cands))
	for _, e := range cands {
		if freeModel {
			// 免费模型不按余额加权（见 weightOfFree），也跳过成本分层——「这模型本来就
			// 不扣积分」比「哪个号实测扣 0」更根本，再分层只剩噪音。
			ws = append(ws, weighted{e: e, w: p.weightOfFree(e, now)})
			continue
		}
		ti, ci := costTier(e)
		if ti == bestTier {
			ws = append(ws, weighted{e: e, w: p.weightOf(e, maxCredits, now), tier: ti, cost1k: ci})
		}
	}
	// 快过期积分两级硬分层（收费模型分支，层内）：
	//   紧急档（urgent，默认 7 天）> 临近档（expiring，默认 14 天，含紧急档）。
	// 本层只要有一个号带紧急积分，就只在紧急号里挑；紧急档全空才轮到临近档；
	// 两级都空则不过滤（ws 保持不变）。
	// 为什么从软加成升级为硬过滤：creditsExpiring 是 credits 的子集，而 credits 项
	// （×10）量级远大于 expiring 项，实测 A(100 积分全快过期) 权重 8.35 仍输给
	// B(2889 积分、无快过期) 的 11.00 —— 快过期积分永远排不上号、到期作废。
	// 修成硬分层后 A 类号必胜；层内再按 expiringWeight/urgentWeight 拉开号与号差距。
	// 放在成本层**之内**：成本层（免费 > 未知 > 收费）仍是外层语义，本过滤只会让
	// 「同价位里先用快过期的」，不会把实测便宜的号换成为烧积分而用的贵号。
	if !freeModel && len(ws) > 1 {
		// 两级：先看紧急档（urgent，默认 7 天）——有号带紧急积分就只在紧急号里选；
		// 紧急档全空再看临近档（expiring，默认 14 天）。两级都空则不过滤。
		urgent, expiring := false, false
		for _, we := range ws {
			if we.e.creditsUrgent > 0 {
				urgent = true
				break
			}
			if we.e.creditsExpiring > 0 {
				expiring = true
			}
		}
		switch {
		case urgent:
			kept := ws[:0]
			for _, we := range ws {
				if we.e.creditsUrgent > 0 {
					kept = append(kept, we)
				}
			}
			ws = kept
		case expiring:
			kept := ws[:0]
			for _, we := range ws {
				if we.e.creditsExpiring > 0 {
					kept = append(kept, we)
				}
			}
			ws = kept
		}
	}
	// 等权重洗牌：仅当存在权重并列（epsilon 比较，防浮点微差让洗牌静默失效）且
	// 候选数超过 top5 时，才对 ws 做 Fisher-Yates 洗牌（且**不消耗 p.randInt64N
	// 注入源**，避免改变 pickWeighted 的确定性语义，见 TestPickDeterministicViaSet
	// RandomSource）。权重全等或存在并列时，按字典序截断会让 uid 靠后的账号永远
	// 进不了 top5（惊群测试 c00 集中 79/100 的根因：c05..c09 被字典序截断、LRU
	// 兜底又只在 top5 内转）。洗牌用独立的 time-seeded 源，只在截断边界制造等
	// 权重随机次序，不影响加权抽签本身的确定性。
	if len(ws) > 5 {
		eq := false
		for i := 1; i < len(ws); i++ {
			if math.Abs(ws[i].w-ws[0].w) < weightEpsilon {
				eq = true
				break
			}
		}
		if eq {
			shuf := rand.New(rand.NewPCG(uint64(now.UnixNano()), uint64(len(ws))))
			shuf.Shuffle(len(ws), func(i, j int) { ws[i], ws[j] = ws[j], ws[i] })
		}
	}
	sort.SliceStable(ws, func(i, j int) bool {
		// costTier 硬过滤后 ws 全员同层，但仍按 cost1k 升序排（tier 2 层内单价低者
		// 在前；tier 0/1 层 cost1k 恒 0，本比较退化为权重比较）——读缓存字段不现算。
		if ws[i].cost1k != ws[j].cost1k {
			return ws[i].cost1k < ws[j].cost1k // 收费层：单价低的在前
		}
		if ws[i].w != ws[j].w {
			return ws[i].w > ws[j].w
		}
		return ws[i].e.a.UID < ws[j].e.a.UID // 稳定兜底（洗牌后此项几乎不触发）
	})
	cands = cands[:0]
	for _, c := range ws {
		cands = append(cands, c.e)
	}
	// candsAll 保留截断前的全候选（权重降序），供 LRU 兜底在全量范围选最旧者，
	// 避免 top5 字典序截断把等权重靠后账号饿死（惊群根因之一）。
	candsAll := cands
	if len(cands) > 5 {
		cands = cands[:5]
	}
	// 防并发撞号：在持锁内基于「上次选中时刻」过滤，但同一批并发 goroutine 会串行进入
	// 本函数（写锁），每个进入者都把 lastUsed 置为 now —— 于是同一瞬间的第 2..N 个
	// 进入者看到前一个账号 lastUsed==now（距今 0 < minPickGap），被自然挤向其他账号。
	// 关键：lastUsed 在锁内赋值，使时间窗口判定在并发下可重入（此前 Acquire 在锁外，
	// 多个 goroutine 在窗口内同时通过校验造成惊群，TestPickAntiThunderingHerd 实证）。
	// 注意：先截断后过滤（截断边界内被挤出的号不回填）——与旧实现语义严格一致。
	eligible := make([]weighted, 0, len(cands))
	for _, we := range ws[:min(len(ws), 5)] {
		if now.Sub(we.e.lastUsed) >= minPickGap {
			eligible = append(eligible, we)
		}
	}
	var e *entry
	if len(eligible) == 0 {
		// top5 全部刚被用过：LRU 兜底，在**全候选 candsAll**（非仅 top5）里选最旧者。
		// 用 usedSeq 单调序号而非 lastUsed 墙钟比较：Windows 等平台 time.Now() 精度
		// ~0.5ms，快速连续选号时所有 lastUsed 完全相等，Before 全 false 会恒选
		// candsAll[0] 导致集中。usedSeq 严格全序，与时间精度无关。
		e = candsAll[0]
		for _, c := range candsAll[1:] {
			if c.usedSeq < e.usedSeq {
				e = c
			}
		}
	} else {
		e = p.pickWeighted(eligible) // eligible 保序 = top5 降序子集，权重直接用预计算值
	}
	if explored {
		// 探索事件日志（§5 可观测性）：选中号此时才确定，故在选中点打出。
		// 毕业结果由相邻的既有日志闭环（免费号无日志、收费号走 NoteModelCost
		// 常规路径）。
		log.Printf("[pool] cost explore model=%s realm=%q acct=%s window=%s",
			reqModel, realm, logfmt.Label(e.a.UID, e.a.Nickname), p.costExploreInterval)
	}
	e.lastUsed = now // 锁内即时标记：下一个进入 pick 的 goroutine 立即看到本号已用
	p.pickSeq++
	e.usedSeq = p.pickSeq // 单调序号：保证 usedSeq 严格全序（防惊群/LRU 的权威依据）
	return e.a
}

// pickEarliestExpiryLocked 全冷却兜底：在非禁用的软冷却/熔断账号中选截止最早的一个。
// 分级：disabled 永不参与；CoolHard（余额耗尽，等签到的号）同样排除——调了必 402，浪费轮换并产生噪音日志；
// CoolSoft 与熔断号允许参与（可能已恢复，失败成本仅一轮换）。
// 被 tried 排除、在途占满的账号同样跳过（维持请求级轮换 + 租约语义）。无任何可用返回 nil。
func (p *Pool) pickEarliestExpiryLocked(tried map[string]bool, now time.Time, realm, producer string) *auth.Auth {
	var best *entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if realm != "" && e.a.Realm() != realm {
			continue // 域过滤：池内跨 realm 的冷却账号不参与本 realm 兜底
		}
		if !servableProducer(p.producerFor(uid)) {
			continue // 生产者过滤与 normal 路径同口径：兜底也不能越界到没有反代实现的客户端
		}
		if !p.producerMatch(uid, producer) {
			continue // 生产者维度过滤（同 normal 路径口径）
		}
		if e.disabled || e.manualDisabled {
			continue // 禁用/手动停用的账号永不参与兜底
		}
		if e.coolKind == CoolHard && !e.until.IsZero() && now.Before(e.until) {
			continue // 余额耗尽号（处于有效 hard 冷却期）不参与兜底：等签到恢复，调了必 402
		}
		if p.inFlightFull(e) {
			continue
		}
		exp := e.expiry(now)
		if exp.IsZero() {
			continue
		}
		if best == nil || exp.Before(best.expiry(now)) {
			best = e
		}
	}
	if best == nil {
		return nil
	}
	log.Printf("WARN: [pool] fallback_earliest_expiry acct=%s until=%s kind=%s", logfmt.Label(best.a.UID, best.a.Nickname), best.expiry(now).Format(time.RFC3339), best.fallbackKind(now))
	best.lastUsed = time.Now()
	// 兜底同样是「选中」，必须与 pick() 正常路径、粘性命中路径（PickByUIDForModel）
	// 一样推进 usedSeq/pickSeq：否则被兜底反复选中的账号 usedSeq 恒为 0，在 pick 的
	// LRU 兜底（按 usedSeq 取最旧）眼里永远是「最旧」，刚被用过就被立刻再选——
	// 防集中/防惊群失效（entry.usedSeq 契约：每次被选中时取 p.pickSeq 自增值）。
	p.pickSeq++
	best.usedSeq = p.pickSeq
	return best.a
}

// inFlightFull 报告账号是否已占满在途名额（max=0 不限 → 恒 false）。
// 调用方需已持 p.mu（读锁或写锁均可，本方法只读上限字段）。上限按 realm
// 分档（global 档 maxInFlightGlobal，WAF 403 修复 P1-1；未设置回落 maxInFlight）。
func (p *Pool) inFlightFull(e *entry) bool {
	limit := p.inFlightLimit(e)
	if limit <= 0 {
		return false
	}
	return e.inFlight.Load() >= int64(limit)
}

// minPickGap 防并发撞号窗口：同一账号在该窗口内不重复被选中（除非 top5 全部刚被用过）。
// 生产默认 100ms；纯加权分布测试可临时置 0 关闭防撞号。
var minPickGap = 100 * time.Millisecond

// weighted 单个候选的选号预计算结果：权重（weightOf，每候选一次）+ 成本分层
// （tier/cost1k，每候选一次）。sort 比较器与 pickWeighted 抽签都只读缓存字段，
// 任何一处现算（旧实现在比较器内重算 costTier、在 pickWeighted 内重算 weightOf）
// 都会翻成 O(n log n) 次冗余浮点/map 查找，且引入两阶段口径分裂。
type weighted struct {
	e      *entry
	w      float64
	tier   int     // costTier 结果缓存（0 免费 / 1 无观测 / 2 收费）
	cost1k float64 // CostPer1k 缓存（tier 2 排序用；tier 0/1 恒 0）
}

// expiringWeight 快过期积分占比的权重系数（三因子之一，issue:积分过期）。
// 取 30：远高于 credits 总量项（×10）。旧值 8 在实测里被总量项压过——A(100 积分、100 快过期)
// 权重 8.35 仍输给 B(2889 积分、0 快过期) 的 11.00，快过期积分永远消耗不掉、到期作废。
// 需要说明的是：这仍然只是**层内**差距调节，真正的「必须先烧快过期积分」由 pick 里的
// 硬分层（anyExpiring）保证，本常量负责让层内多个带快过期积分的号不要平均分摊。
const expiringWeight = 30.0

// urgentWeight 紧急档（比临近档更短窗口）积分占比的额外权重系数。两级判定下
// 硬分层已经保证「有紧急档先烧紧急档」，本常量负责在多个紧急号之间继续拉开差距，
// 避免平均分摊；取值与 expiringWeight 同量级（它是子集，两项叠加不冲突）。
const urgentWeight = 30.0

// pickWeighted 三因子加权随机（claude-api selectWeightedRandom 参考口径）：
//
//		weight = credits 比例 × 10 + 快过期积分占比 × expiringWeight + idleWeight
//
//	  - credits 比例 = 该号 credits / 全集最大 credits（避免量纲爆炸；全集口径：
//	    tier 过滤前的全部 healthy 候选，与截断排序共享基准——见 weighted 预计算注释）
//	  - 快过期积分占比 = creditsExpiring/credits（×expiringWeight，issue:积分过期）
//	  - idleWeight = min(距 lastUsed 小时数 × idleWeightPerHour, idleWeightMax)；从未使用给满分
//
// credits 全 0 时仍按 idle+expiring 加权（不退化均匀随机）。
// 权重为浮点，用 int64 定点（×1e6）抽签可保持确定性随机源注入（randInt64N 语义不变）。
// 随机源优先用 p.randInt64N（仅供测试注入确定性），nil 时回退 math/rand/v2 全局源。
// 候选携带调用方预计算的权重（weighted.w，maxCredits/now 均已按全集口径算好），
// 本函数**不再调用 weightOf**——单次 pick 内每个候选的权重只算一次，预计算与抽签
// 共用同一数值（旧实现在 eligible 子集上用子集 maxCredits 重算第二遍，两次口径
// 分裂：全集最大 credits 号被 minPickGap 挤出后，子集内 credits 比例整体膨胀）。
func (p *Pool) pickWeighted(cands []weighted) *entry {
	const scale = 1_000_000 // 定点放大：int64 累加权重大整数抽签
	weights := make([]int64, len(cands))
	var total int64
	for i, c := range cands {
		// 四舍五入并保底权重 ≥1：向零截断会让 w<1/scale 的低权重号权重归零，
		// 彻底失去被抽中机会（候选少时加剧选号集中，惊群测试的放大因子之一）。
		// 保底 ≥1 同时保证 total ≥ len(cands) > 0（抽签分支无需 total<=0 兜底）。
		wi := int64(c.w*scale + 0.5)
		if wi < 1 {
			wi = 1
		}
		weights[i] = wi
		total += wi
	}
	rnd := rand.Int64N
	if p.randInt64N != nil {
		rnd = p.randInt64N
	}
	r := rnd(total)
	var acc int64
	for i := range cands {
		acc += weights[i]
		if r < acc {
			return cands[i].e
		}
	}
	return cands[len(cands)-1].e
}

// weightEpsilon 等权重判定的浮点容差：权重公式微调后权重不再位级相等，
// 精确相等比较会让等权重洗牌静默失效、回到字典序截断饿死问题。
const weightEpsilon = 1e-9

// weightOf 计算单个账号的收费模型三因子权重。单次 pick 内对每个候选只调用一次
// （预计算存入 weighted.w，sort 比较器与 pickWeighted 均读缓存不重算）。
func (p *Pool) weightOf(e *entry, maxCredits int64, now time.Time) float64 {
	if p.weightOfHook != nil {
		p.weightOfHook() // DeptestOnly 观测：验证单次 pick 只算一次
	}
	if p.weightOfMaxHook != nil {
		p.weightOfMaxHook(maxCredits) // DeptestOnly 观测：验证全集口径
	}
	w := 1.0
	// 1. credits 比例 ×10（会计入 mid-credit 锚点，避免全员 0 时 credits 项为 0）。
	if maxCredits > 0 {
		w += float64(e.credits) / float64(maxCredits) * 10
	}
	// 1b. 快过期积分加成（issue:积分过期）：官方活动赠送的奖励积分按批过期，
	// 不用就作废。creditsExpiring 占总量比例越高，越应优先被消耗——把"快过期
	// 占比"作为一个独立的强权重项（×expiringWeight），让快过期积分多的号优先选。
	// 与成本分层（costTier 优先免费）正交：那是按"实测扣费"分层，这是按"过期紧迫度"。
	if e.credits > 0 && e.creditsExpiring > 0 {
		w += float64(e.creditsExpiring) / float64(e.credits) * expiringWeight
	}
	// 1c. 紧急档加成（两级判定的第二因子）：urgent ⊆ expiring，占总量比例越高，
	// 越该在这层里被优先烧掉。
	if e.credits > 0 && e.creditsUrgent > 0 {
		w += float64(e.creditsUrgent) / float64(e.credits) * urgentWeight
	}
	// 2. 闲置补偿。
	if e.lastUsed.IsZero() {
		w += p.idleWeightMax // 从未使用 → 满分
	} else {
		hours := now.Sub(e.lastUsed).Hours()
		idleW := hours * p.idleWeightPerHour
		if idleW > p.idleWeightMax {
			idleW = p.idleWeightMax
		}
		if idleW < 0 {
			idleW = 0 // lastUsed 在未来（时钟回拨）时钳 0
		}
		w += idleW
	}
	// （原第 3 因子「成功率 EMA ×3」已删，success-ema-review §4：双饱和计数器对
	// 真实成功率不敏感、成熟池退化为与默认值重合的常数 1.5、失败侧与熔断器
	// 100% 同源——机制名存实亡且冗余，删除后 weightOf 为三因子。）
	// 调用前提：本函数只服务收费模型；零积分模型请用 weightOfFree（见其注释说明
	// 「为什么免费模型不能按余额加权」）。两支的判定分叉在 pick 的 freeModel 参数。
	return w
}

// weightOfFree 免费模型的选号权重：只保留闲置补偿，**不读 credits / creditsExpiring**。
//
// 为什么单独一支：免费模型（目录 credits=x0.00 / "-free" 后缀 / kilo 全量免费）跑一次
// 不扣任何号的积分，余额与快过期紧迫度都不再是「谁该接这一单」的理由。继续按余额项
// 加权只会把流量堆到余额最高的号上，把它的上游限额（429 / 日额度）白耗掉，而余额低的
// 号闲置——实测 B(2889 积分) 吃走绝大部分免费流量，A(0 积分、其实同样能跑免费模型) 饿死。
//
// 保留闲置补偿的理由：它同时承担「防热点」职责——刚被用过的号权重低，流量自然摊开，
// 这正是免费模型想要的（所有号在免费模型上等价，唯一要避免的是单号被打爆）。
// 不保留任何余额项：即使某号 credits 为 0 也不影响它跑免费模型（免费调用不扣积分）；
// 某号 credits 为 0 且模型其实收费时，它根本不在这条分支上（freeModel 由目录判定，
// 不由余额判定）——兜底的正确性由 costTier 路径负责，不靠这里。
//
// 与 weightOf 的分工：那个算收费模型的「谁有积分、谁快过期、谁闲置」；这个只算
// 「谁最久没被用过」。两个函数共用闲置窗口参数（idleWeightPerHour / idleWeightMax）。
func (p *Pool) weightOfFree(e *entry, now time.Time) float64 {
	if p.weightOfHook != nil {
		p.weightOfHook() // DeptestOnly 观测：与 weightOf 同口径计入「每候选一次」
	}
	w := 1.0 // 基线：保证 pickWeighted 的定点权重恒 ≥1（见其宽度保底注释）
	if e.lastUsed.IsZero() {
		return w + p.idleWeightMax // 从未使用 → 满分
	}
	hours := now.Sub(e.lastUsed).Hours()
	idleW := hours * p.idleWeightPerHour
	if idleW > p.idleWeightMax {
		idleW = p.idleWeightMax
	}
	if idleW < 0 {
		idleW = 0 // lastUsed 在未来（时钟回拨）时钳 0
	}
	return w + idleW
}

// servableProducer 报告某生产者（AI 客户端）的账号今天能不能真的承接对话流量。
//
// 已走通端到端反代的两家：
//
//	workbuddy → {chatBase}/v2/chat/completions（桌面端头族，见 upstream/headers.go）
//	zcode     → https://open.bigmodel.cn/api/paas/v4/chat/completions
//	kilo      → https://api.kilo.ai/api/openrouter/chat/completions
//	            （匿名免费通道，无需 key，见 upstream/kilo.go）
//	            （智谱账号自带的 49 位 id.secret，Bearer 即可，见 upstream/zcode.go）
//
// qoder → https://gateway.qoder.com.cn（COSY 签名协议，见 upstream/qoder.go）。
//
// 未接入的来源可以进池、管理页要看得到、余额也要能查，但选号一律跳过——拿别家的
// 凭据去打别家上游，轻则 4xx 重则被风控标记，属于「错得比没有更坏」。
//
// 空串（历史凭证没有台账标注）按 workbuddy 处理，保证零回归。
// 再接入一家上游时改这一个函数即可放开。
func servableProducer(producer string) bool {
	return producer == "" || producer == "workbuddy" || producer == "zcode" ||
		producer == "opencode" || producer == "kilo" || producer == "qoder"
}

// producerMatch 报告账号是否属于请求指定的生产者。非空时要求精确匹配台账/凭证上的
// producer——请求写了 "zcode:xxx" 就绝不允许落到 workbuddy 号上（凭据不同构，互发会被
// 上游当异常流量）。
//
// 空串归一为 workbuddy（与 producerAllowed / deadKey / producerFor 第三级回落同口径）：
// 空串在网关里的语义就是「CN 默认那家」。这里**不能**直接放行——否则 zcode 号（realm 也是
// cn，导入时写死）会进入 workbuddy 模型的候选：智谱凭据打 workbuddy 的模型名 → 上游 11102
// "该后端无此模型"，逐号封 6h 后轮转末态变 ErrModelBlocked，该模型被错标「池级不可用」24h。
//
// 调用方必须已持 p.mu（producerFor 读 p.producerOf 与 p.byUID）。
func (p *Pool) producerMatch(uid, producer string) bool {
	if producer == "" {
		producer = "workbuddy"
	}
	return p.producerFor(uid) == producer
}
