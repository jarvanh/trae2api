// Package pool 账号池：内存索引 + 冷却/禁用状态机 + state.json 持久化。
//
// 挑选策略（主人 2026-09-26 定，严格规则序，非加权）：
//
//	① 名下有最早到期权益包的账号优先 —— 临期积分必须先消耗
//	② 并列时剩余积分最少者优先
//	③ 仍并列时 UID 升序（稳定，避免 map 随机遍历抖动）
package pool

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"trae2api/internal/auth"
)

// unknownExpire 未探测到权益包时的排序键：视为无穷远，排在所有已知账号之后。
// 理由：宁可让已探明的临期账号先上，也不要让未知账号抢占位置。
const unknownExpire int64 = 1 << 62

// PackState 本地积分包账本条目（持久化于 state.json）。
// 数据源：每小时探测轮的 upstream.PackList 全量校正 + 流内 notify_usage FIFO 扣减。
type PackState struct {
	Desc     string `json:"desc,omitempty"`
	Limit    int64  `json:"limit"`
	Used     int64  `json:"used"`
	ExpireAt int64  `json:"expire_at"`
}

// CoolKind 冷却类型。
type CoolKind int

const (
	CoolPlan CoolKind = iota // 1005 plan 权益不足 → 12h 长冷却
	CoolSoft                 // 429/404 → 60s 短冷却（404 不累计 errCount）
	CoolErr                  // 连续错误 → 10m 中冷却
)

func (k CoolKind) String() string {
	switch k {
	case CoolPlan:
		return "plan_limit"
	case CoolSoft:
		return "soft_rate"
	case CoolErr:
		return "error_threshold"
	}
	return "unknown"
}

// Status 单个账号对外暴露的状态（脱敏，不含 token）。
type Status struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	Credits  int64  `json:"credits"`
	// NearestExpire 最早到期的权益包时间（0 表示未探测），挑选规则①的排序键。
	NearestExpire int64     `json:"nearest_expire,omitempty"`
	WorkCredits   float64   `json:"work_credits"`
	Cooling       bool      `json:"cooling"`
	Until         time.Time `json:"until,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	WorkCooling   bool      `json:"work_cooling"`
	WorkUntil     time.Time `json:"work_until,omitempty"`
	WorkReason    string    `json:"work_reason,omitempty"`
	// Disabled = session 失效硬禁用（需重登或换文件恢复）；Enabled = 软开关（用户可逆启停）。
	// 对外暴露：Disabled 与 Enabled 都为 false 才算可被 Pick（healthy）。
	Disabled bool `json:"disabled"`
	Enabled  bool `json:"enabled"`
	ErrCount int  `json:"err_count,omitempty"`

	// 运行态指标（借鉴自 workbuddy2api）
	InFlight     int       `json:"in_flight"`
	SuccessCount int64     `json:"success_count,omitempty"`
	ErrTotal     int64     `json:"err_total,omitempty"`
	LastSuccess  time.Time `json:"last_success,omitempty"`
	LastErr      time.Time `json:"last_err,omitempty"`
}

type entry struct {
	a *auth.Auth
	// nearestExpire 账号名下最早到期的未用完权益包时间（Unix 秒），0 表示未探测。
	// 由 SetNearestExpire 注入（数据源 upstream.PackList），是挑选规则①的依据。
	nearestExpire int64
	credits       int64
	packs         []PackState // 本地积分包账本（空 = 尚未同步，等每小时探测轮）
	workCredits   float64
	disabled      bool // session dead 硬禁用
	enabled       bool // 用户软开关（默认 true），false 时 Pick 跳过
	reason        string
	until         time.Time
	workReason    string
	workUntil     time.Time
	errCount      int
	workErrCount  int
	// models 该账号实测可见的 config_name 集合（数据源 get_detail_param）。
	// nil = 尚未探测：选号时不做能力限制（宁可不限制，也不要凭空 503）。
	// solo_agent 通道下模型集按账号不同（实测 4 号分别 68/68/69/71 条），
	// 不做能力过滤会把只属于某账号的模型（free/flash/pro/claude-opus-5）
	// 轮到没有它的账号上，变成间歇性失败。只存内存、不落 state.json：
	// 每轮目录刷新重建，持久化反而会把已下线的模型钉死半天。
	models map[string]bool

	// modelBlocks (号,模型) 级 1005 门禁拉黑：账本有钱仍被上游回 1005 =
	// 上游按模型限制套餐（2026-10-27 实弹：kimi-k3.1-pro 全号 1005、各号
	// 账本 3000+），不是账号权益耗尽，绝不能按老逻辑冷却账号。只存内存：
	// 重启清零 + TTL 自愈，上游放开后自动恢复尝试。
	modelBlocks map[string]time.Time

	// maxModels 该账号实测带 __max 档的 config_name 集合（与 models 同源，
	// 同一轮 get_detail_param 写入）。nil = 未探测：max 权益门控不生效（保守
	// 放行）；非 nil（含空集）= 已探测，max 选号只认集合内的模型。max 档是
	// 账号权益而非公共能力：上游按账号 entitlement 下发档位，无权益账号打
	// max 请求直接被拒（同类项目 wangqi233/trae2api 注释实证：报 4001 param
	// invalid）。请求侧不加过滤就会把 max 请求反复打到无权益号上空烧轮次。
	// 只存内存，每轮目录刷新重建（理由同 models）。
	maxModels map[string]bool
	// maxBlocks (号,模型) 级 __max 档拉黑：该号对 max 请求吃 4022/4001 =
	// 上游按账号权益下发档位，不是参数错误。与 modelBlocks 同纪律：只存
	// 内存、TTL 自愈；仅封 max 改写，该号 dev 档照常可用。
	maxBlocks map[string]time.Time

	// 签到设备轮换代数与 9074 退避状态（持久化于 state.json，跨重启生效）。
	// 代数只增不减：被风控标记的设备号一旦弃用就不再回头。
	checkinGen        int
	checkinRetryAfter time.Time
	checkinRetryCount int

	// 运行态在途租约与三因子统计
	inFlight     int
	lastUsed     time.Time
	successCount int64
	errTotal     int64
	lastSuccess  time.Time
	lastErr      time.Time
}

func (e *entry) healthy(now time.Time) bool {
	if e.disabled || !e.enabled {
		return false
	}
	if !e.until.IsZero() && now.Before(e.until) {
		return false
	}
	return true
}

func (e *entry) healthyWork(now time.Time) bool {
	if e.disabled || !e.enabled {
		return false
	}
	if !e.workUntil.IsZero() && now.Before(e.workUntil) {
		return false
	}
	return true
}

// stateEntry state.json 单账号持久化条目。
type stateEntry struct {
	Credits     int64     `json:"credits"`
	WorkCredits *float64  `json:"work_credits,omitempty"`
	Disabled    bool      `json:"disabled"`
	Enabled     *bool     `json:"enabled,omitempty"` // 指针：旧文件缺省时按 true 处理，不写回脏值
	Reason      string    `json:"reason,omitempty"`
	Until       time.Time `json:"until,omitempty"`
	WorkReason  string    `json:"work_reason,omitempty"`
	WorkUntil   time.Time `json:"work_until,omitempty"`
	// 签到设备轮换代数与 9074 退避状态；旧文件缺省为 0 / 零值（基线设备号）。
	CheckinGen        int       `json:"checkin_device_gen,omitempty"`
	CheckinRetryAfter time.Time `json:"checkin_retry_after,omitempty"`
	CheckinRetryCount int       `json:"checkin_retry_count,omitempty"`

	// 最早到期的未用完权益包时间（Unix 秒；0=未探测）。必须落盘：
	// 选号规则①（最早过期优先）的唯一数据源，重启清零会让规则①失效、
	// 退化成规则②（积分最少者胜），积分最多的账号被结构性轮空
	//（2026-10-16 事故：D 账号临期积分无法被优先消耗）。旧文件缺省为 0。
	NearestExpire int64 `json:"nearest_expire,omitempty"`

	// Packs 本地积分包账本（2026-10-16 流内记账定案）。旧文件缺省为空，
	// 服务启动后的首轮探测（RunExpireProbeLoop 启动即探）即全量写入。
	Packs []PackState `json:"packs,omitempty"`
}

// stateFile 持久化格式。
type stateFile struct {
	Accounts map[string]stateEntry `json:"accounts"`
	// 每日 SOLO 积分消耗闸（credit.daily_limit）的运行态，跨重启不丢失。
	DailyDate string `json:"daily_date,omitempty"`
	DailyUsed int64  `json:"daily_used,omitempty"`
}

// Pool 账号池。
type Pool struct {
	mu          sync.RWMutex
	byUID       map[string]*entry
	stateFp     string
	affinity    map[string]affinityEntry
	affinityTTL time.Duration

	// 积分消耗策略（0 值 = 关闭过滤，保持旧行为）。
	// expiringWindow <= 0 时临期过滤跳过（不把账号误判为临期）。
	onlyExpiring   bool
	expiringWindow time.Duration
	dailyLimit     int64
	dailyUsed      int64
	dailyDate      string // 东八区自然日 "YYYY-MM-DD"
}

// SetCreditPolicy 配置积分消耗策略。必须在服务启动时、接收请求前调用。
// onlyExpiring=true 时选号只认「最早到期包在 now..now+expiringWindow 内」的账号。
// dailyLimit>0 时全局每日 SOLO 积分消耗达上限即拒请求。
func (p *Pool) SetCreditPolicy(onlyExpiring bool, expiringWindow time.Duration, dailyLimit int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onlyExpiring = onlyExpiring
	p.expiringWindow = expiringWindow
	p.dailyLimit = dailyLimit
}

// chinaDay 东八区自然日键（每日额度按北京时间零点重置）。
func chinaDay(t time.Time) string {
	return t.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
}

// dailyCheckLocked 每日额度刷新与判定（持锁）。返回 true = 还有额度。
func (p *Pool) dailyCheckLocked(now time.Time) bool {
	if p.dailyLimit <= 0 {
		return true
	}
	day := chinaDay(now)
	if p.dailyDate != day {
		p.dailyDate = day
		p.dailyUsed = 0
	}
	return p.dailyUsed < p.dailyLimit
}

// DailyUsage 返回当日已消耗积分与上限（上限 0 = 不限）。
func (p *Pool) DailyUsage() (used, limit int64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	if p.dailyLimit > 0 && p.dailyDate != chinaDay(now) {
		return 0, p.dailyLimit
	}
	return p.dailyUsed, p.dailyLimit
}

type affinityEntry struct {
	uid      string
	lastSeen time.Time
}

// New 构建池；stateFp 非空时尝试加载旧状态。
func New(stateFp string) *Pool {
	p := &Pool{
		byUID:       map[string]*entry{},
		stateFp:     stateFp,
		affinity:    map[string]affinityEntry{},
		affinityTTL: 30 * time.Minute,
	}
	if stateFp != "" {
		p.load()
	}
	return p
}

// Acquire 尝试为指定账号获取在途并发名额（无论是否满载均计数，调用方需注意配合 Release）。
func (p *Pool) Acquire(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.inFlight++
		return true
	}
	return false
}

// Release 释放指定账号的在途并发名额。
func (p *Pool) Release(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok && e.inFlight > 0 {
		e.inFlight--
	}
}

// RecordSuccess 记录指定账号成功调用一次，清零连续错误计数并更新成功统计与最后成功时间。
func (p *Pool) RecordSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.successCount++
		e.lastSuccess = time.Now()
		e.errCount = 0
	}
}

// RecordError 记录指定账号错误一次，累计总错误数。
func (p *Pool) RecordError(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.errTotal++
		e.lastErr = time.Now()
	}
}

// Add 加入账号；已存在则保留原状态、更新凭证。
func (p *Pool) Add(a *auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[a.UID]; ok {
		e.a = a // 保留 credits/cooling/enabled 状态
		return
	}
	p.byUID[a.UID] = &entry{a: a, enabled: true}
}

// SyncToDir 用最新扫描结果对齐池：新账号加入、消失的账号剔除（状态保留）。
func (p *Pool) SyncToDir(auths []*auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	for _, a := range auths {
		seen[a.UID] = true
		if e, ok := p.byUID[a.UID]; ok {
			e.a = a
		} else {
			p.byUID[a.UID] = &entry{a: a, enabled: true}
		}
	}
	for uid := range p.byUID {
		if !seen[uid] {
			delete(p.byUID, uid)
		}
	}
}

// Remove 删除账号（仅清内存索引与 state.json 条目；auths/trae-{uid}.json 由调用方删）。
// 不存在返回 false，调用方据此决定 404。
func (p *Pool) Remove(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.byUID[uid]; !ok {
		return false
	}
	delete(p.byUID, uid)
	p.saveLocked()
	return true
}

// SetEnabled 切换账号软开关；不影响 disabled（session dead）状态。
// reason 仅在关闭时记录。不存在返回 false。
func (p *Pool) SetEnabled(uid string, enabled bool, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.enabled = enabled
	if !enabled && reason != "" {
		e.reason = reason
	}
	if enabled {
		// 重新启用时清掉软关闭的 reason；disabled/cooling 不动
		if e.reason != "" && !e.disabled && e.until.IsZero() {
			e.reason = ""
		}
	}
	p.saveLocked()
	return true
}

// Pick 返回规则序最优的账号；无可用返回 nil。
func (p *Pool) Pick() *auth.Auth {
	return p.PickExcluding(nil)
}

// servesLocked 判断账号（持锁）在 now 时刻是否健康且有能力承接 model。
//
// model 为空 = 不限制；账号 models==nil = 尚未探测，按「可服务」处理。
// 这条兜底很关键：能力数据缺失时宁可不限制，也不能让整池凭空 503。
func (p *Pool) servesLocked(e *entry, model string, now time.Time) bool {
	return p.servesTierLocked(e, model, false, now)
}

// servesTierLocked servesLocked 的档位扩展：wantMax 时额外要求账号具备该模型
// __max 权益（maxModels==nil 未探测 → 保守放行，与 models 缺失同一纪律）。
// 同时叠加「只使用临期积分」过滤（仅 SOLO 选号路径，Work 通道不走这里）。
func (p *Pool) servesTierLocked(e *entry, model string, wantMax bool, now time.Time) bool {
	if !e.healthy(now) {
		return false
	}
	if !p.creditAllowedLocked(e, now) {
		return false
	}
	if model != "" && e.models != nil && !e.models[model] {
		return false
	}
	if e.blockedFor(model, now) {
		return false
	}
	if wantMax && model != "" {
		if e.maxModels != nil && !e.maxModels[model] {
			return false
		}
		if e.maxBlockedFor(model, now) {
			return false
		}
	}
	return true
}

// creditAllowedLocked 临期过滤：开启后只放行最早到期积分包落在
// [now, now+expiringWindow] 内的账号；未探测（0）或已过期包不算临期。
// 未开启时全部放行。调用方持 p.mu（RLock 或 Lock）。
func (p *Pool) creditAllowedLocked(e *entry, now time.Time) bool {
	if !p.onlyExpiring || p.expiringWindow <= 0 {
		return true
	}
	exp := e.nearestExpire
	if exp <= 0 {
		return false
	}
	return exp >= now.Unix() && exp <= now.Add(p.expiringWindow).Unix()
}

// maxBlockedFor 同 blockedFor，作用于 __max 档拉黑表。独立于 1005 门禁表：
// 两类拉黑的语义与自愈条件不同，混用会让 1005 的 TTL 清理误伤 max 记录。
func (e *entry) maxBlockedFor(model string, now time.Time) bool {
	if model == "" || len(e.maxBlocks) == 0 {
		return false
	}
	t, ok := e.maxBlocks[model]
	if !ok {
		return false
	}
	return now.Sub(t) < modelBlockTTL
}

// modelBlockTTL (号,模型) 拉黑的存活期：到期自动重试（上游可能已放开该模型）。
const modelBlockTTL = time.Hour

// blockedFor 判断该账号是否因 1005 门禁被拉黑某模型。
// 纯读：调用方可能持 RLock（pickExcludingModel / pickBestCandidateLocked），
// 这里绝不能删 map 项（写操作会数据竞争）；过期项由 BlockModel 写锁内顺手清理。
func (e *entry) blockedFor(model string, now time.Time) bool {
	if model == "" || len(e.modelBlocks) == 0 {
		return false
	}
	t, ok := e.modelBlocks[model]
	if !ok {
		return false
	}
	return now.Sub(t) < modelBlockTTL
}

// BlockModel 拉黑 (号,模型) 对：该账号账本有钱却对某模型吃 1005（模型级套餐门禁）。
// 选号时跳过该组合（见 servesLocked），但不影响账号对其他模型的可用性。
func (p *Pool) BlockModel(uid, model string) {
	if model == "" {
		return
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		if e.modelBlocks == nil {
			e.modelBlocks = map[string]time.Time{}
		}
		e.modelBlocks[model] = now
		// 写锁内顺手清过期项，防止长期运行下 map 无界增长（每 (号,模型) 一条，很小但白占）。
		for m, t := range e.modelBlocks {
			if now.Sub(t) >= modelBlockTTL {
				delete(e.modelBlocks, m)
			}
		}
	}
}

// ModelKnown 判断 model 是否被至少一个账号的能力集覆盖（不看健康度）。
//
// 调用方用它决定「要不要开能力过滤」：所有账号都没报告过的名字（Work 透传模型、
// 或能力数据还没探到）必须回退成「不限制」。能力过滤是优化，不是闸门 ——
// 拿缺失的数据去拒请求，会把本来能跑通的调用打死。
func (p *Pool) ModelKnown(model string) bool {
	if model == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, e := range p.byUID {
		if e.models[model] {
			return true
		}
	}
	return false
}

// Healthy 返回当前健康账号快照（不含能力过滤），供模型目录跨账号刷新用。
func (p *Pool) Healthy() []*auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	out := make([]*auth.Auth, 0, len(p.byUID))
	for _, e := range p.byUID {
		if e.healthy(now) && e.a != nil {
			out = append(out, e.a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

// SetModels 记录某账号实测可见的 config_name 集合（数据源 get_detail_param）。
// 传空切片 = 清除能力信息（恢复「不限制」语义）。属运行态数据，不落 state.json：
// 服务启动后首轮模型目录刷新即重建，持久化反而会把已下线的模型钉死半天。
func (p *Pool) SetModels(uid string, ids []string) {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			set[id] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		if len(set) == 0 { // 空集 = 清除，恢复「不限制」语义
			e.models = nil
		} else {
			e.models = set
		}
	}
}

// SetMaxModels 记录某账号实测带 __max 档的 config_name 集合（与 SetModels
// 同源同轮写入）。传 nil = 清除（恢复「未探测」语义）；传空切片 = 探测过但
// 全无 __max 档 —— 这是有价值的负知识，max 选号会过滤该号，不能与「未探测」
// 混为一谈。只存内存：每轮目录刷新重建。
func (p *Pool) SetMaxModels(uid string, ids []string) {
	if ids == nil {
		p.mu.Lock()
		if e, ok := p.byUID[uid]; ok {
			e.maxModels = nil
		}
		p.mu.Unlock()
		return
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			set[id] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.maxModels = set // 空切片 → 空 map：探测过、全无 __max 档
	}
}

// MaxServed 判断池里是否存在能以 max 档承接 model 的账号。任一号未探测
// （maxModels==nil）都视为可能可服务 —— 未探测号在逐号门控（AccountMaxEntitled）
// 处会放行，池级判断也必须放行，否则两侧口径打架；仅当全部已探测号都无该
// 权益时返回 false，调用方据此把裸名升级整体降回 dev 档 —— 升级了也必然
// 全号 4022，只会白烧轮次。数据缺失时不拦请求（与 ModelKnown 的「过滤是
// 优化不是闸门」同一纪律）。
func (p *Pool) MaxServed(model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, e := range p.byUID {
		if e.maxModels == nil || e.maxModels[model] {
			return true
		}
	}
	return false
}

// AccountMaxEntitled 判断 uid 当前是否可按 max 档请求 model：未探测号放行；
// 已探测号必须在权益集内且未处于 max 拉黑期。
func (p *Pool) AccountMaxEntitled(uid, model string) bool {
	if model == "" {
		return true
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok || e.maxModels == nil {
		return true
	}
	if !e.maxModels[model] {
		return false
	}
	return !e.maxBlockedFor(model, time.Now())
}

// BlockMaxModel 拉黑 (号,模型) 的 __max 档：该号对 max 请求吃 4022/4001 =
// 上游按账号权益下发档位，换号可能解决（同模型其他号可正常 max）。仅封
// max 改写，该号 dev 档照常可用；TTL 1h 自愈重试。
func (p *Pool) BlockMaxModel(uid, model string) {
	if model == "" {
		return
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		if e.maxBlocks == nil {
			e.maxBlocks = map[string]time.Time{}
		}
		e.maxBlocks[model] = now
		for m, t := range e.maxBlocks {
			if now.Sub(t) >= modelBlockTTL {
				delete(e.maxBlocks, m)
			}
		}
	}
}

// expireKey 规则①的排序键：最早到期时间；未探测（0）视为无穷远排最后。
func expireKey(e *entry) int64 {
	if e.nearestExpire <= 0 {
		return unknownExpire
	}
	return e.nearestExpire
}

// affinityExpireSlack 临期压制阈值：绑定账号的最早到期比全局最优账号晚超过该值，
// 就放弃会话粘性、改绑到更临期的账号。取 1h 是为了避免到期时间接近的两个账号
// 反复互抢（微抖动），同时保证「先烧临期积分」这条规则①不被粘性长期架空。
const affinityExpireSlack = time.Hour

// expirePressure 判断 best 是否比 bound 明显更临期，需要抢占会话粘性。
//
// 背景（2026-10-23 事故）：PickAffinity 原先只看绑定账号是否 healthy，
// 一次 4001 错误风暴把 D 号打冷却、粘性被重写到到期最晚的 175 号；
// 冷却恢复后绑定不回切，导致临期积分整日无人消耗。此处用「到期压力」
// 在每次复用绑定前做一次规则①校正。
//
// bound 未探测（0）视为无穷远：任何已探明到期的 best 都构成压制。
func expirePressure(best, bound *entry) bool {
	if best == nil || bound == nil || best == bound {
		return false
	}
	if best.nearestExpire <= 0 {
		return false
	}
	if bound.nearestExpire <= 0 {
		return true
	}
	return best.nearestExpire+int64(affinityExpireSlack/time.Second) < bound.nearestExpire
}

// bestByRuleLocked 按规则序返回最优健康账号（只读，不修改 lastUsed / 绑定）。
// 与 PickExcluding 同口径，供临期压制判断使用。model 非空时叠加能力过滤，
// wantMax 时再叠加 __max 权益过滤。
func (p *Pool) bestByRuleLocked(tried map[string]bool, now time.Time, model string, wantMax bool) *entry {
	var best *entry
	var bestUID string
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !p.servesTierLocked(e, model, wantMax, now) {
			continue
		}
		if best == nil || betterEntry(e, best, uid, bestUID) {
			best, bestUID = e, uid
		}
	}
	return best
}

// betterEntry 严格规则序比较（非加权）：两条规则依次判定，
// 前一条定不出胜负才看下一条，全部并列则比 UID 保证结果稳定。
//
//	① 最早过期者胜（先消耗临期积分，避免过期作废）
//	② 并列则积分最少者胜（匀一匀，防止旱的旱死涝的涝死）
//	③ 再并列则 UID 升序
func betterEntry(cand, best *entry, candUID, bestUID string) bool {
	a, b := expireKey(cand), expireKey(best)
	if a != b {
		return a < b
	}
	if cand.credits != best.credits {
		return cand.credits < best.credits
	}
	return candUID < bestUID
}

// PickExcluding 同上，但跳过 tried 中的 uid（请求级轮换）。
func (p *Pool) PickExcluding(tried map[string]bool) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	// 每日额度已耗尽：直接返回无可用账号。
	if !p.dailyCheckLocked(now) {
		return nil
	}
	var best *entry
	var bestUID string
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !e.healthy(now) {
			continue
		}
		if !p.creditAllowedLocked(e, now) {
			continue
		}
		if best == nil || betterEntry(e, best, uid, bestUID) {
			best, bestUID = e, uid
		}
	}
	if best == nil {
		return nil
	}
	return best.a
}

const minPickGap = 100 * time.Millisecond

// pickBestCandidateLocked 综合健康检查、在途租约、规则序与防惊群窗口选号。
// 排序口径与 PickExcluding 完全一致（betterEntry），保证两条选号路径行为统一；
// 这里额外叠加在途租约筛选与 100ms 防惊群窗口（短名单内优先挑久未使用的）。
// pickBestCandidateLocked 综合健康检查、在途租约、规则序与防惊群窗口选号。
// model 非空时只在能力匹配的账号里选（见 servesLocked）。
func (p *Pool) pickBestCandidateLocked(tried map[string]bool, now time.Time, model string, wantMax bool) *entry {
	type uidEntry struct {
		uid string
		e   *entry
	}
	ces := make([]uidEntry, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !p.servesTierLocked(e, model, wantMax, now) {
			continue
		}
		ces = append(ces, uidEntry{uid: uid, e: e})
	}
	if len(ces) == 0 {
		return nil
	}

	// 严格规则序（同 PickExcluding）：最早过期 → 积分最少 → UID 升序
	sort.Slice(ces, func(i, j int) bool {
		return betterEntry(ces[i].e, ces[j].e, ces[i].uid, ces[j].uid)
	})
	top := make([]*entry, 0, 5)
	for i := 0; i < len(ces) && i < 5; i++ {
		top = append(top, ces[i].e)
	}

	eligible := make([]*entry, 0, len(top))
	for _, e := range top {
		if now.Sub(e.lastUsed) >= minPickGap {
			eligible = append(eligible, e)
		}
	}
	var selected *entry
	if len(eligible) == 0 {
		selected = top[0]
		for _, c := range top[1:] {
			if c.lastUsed.Before(selected.lastUsed) {
				selected = c
			}
		}
	} else {
		selected = eligible[0]
	}
	selected.lastUsed = now
	return selected
}

// PickAffinity 优先按 sessionKey 会话粘性返回健康账号；未命中或已冷却则降级择优并绑定，
// 保持同一会话持续使用同一账号，最大化大模型服务端 Prompt/KV Cache 命中率。
func (p *Pool) PickAffinity(sessionKey string, tried map[string]bool) *auth.Auth {
	return p.PickAffinityForModel(sessionKey, tried, "")
}

// PickAffinityForModel 同 PickAffinity，但只在能力上可承接 model 的账号里选/绑定。
//
// 必要性：solo_agent 通道下模型集按账号漂移（实测 4 号 68/68/69/71 条，
// free/flash/pro/claude-opus-5 只在其中一个号上）。若粘性绑定与能力无关，
// 这些模型会间歇性 400/503 —— 列表说有、轮到没有该模型的号又失败。
// model 为空 = 不做能力限制（等价旧行为）。
func (p *Pool) PickAffinityForModel(sessionKey string, tried map[string]bool, model string) *auth.Auth {
	return p.pickAffinity(sessionKey, tried, model, false)
}

// PickAffinityForTier 同 PickAffinityForModel，wantMax=true 时额外要求账号
// 具备该 __max 档权益（见 servesTierLocked）：max 权益按账号漂移，无权益号
// 提前出局，不靠请求打出去吃 4022 才发现。
func (p *Pool) PickAffinityForTier(sessionKey string, tried map[string]bool, model string, wantMax bool) *auth.Auth {
	return p.pickAffinity(sessionKey, tried, model, wantMax)
}

func (p *Pool) pickAffinity(sessionKey string, tried map[string]bool, model string, wantMax bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	// 每日额度耗尽：整个选号路径直接返回 nil（请求层据此返回 503）。
	if !p.dailyCheckLocked(now) {
		return nil
	}

	// 1. 若提供了 sessionKey，优先复用健康的已有绑定账号
	if sessionKey != "" {
		if aff, ok := p.affinity[sessionKey]; ok {
			if tried == nil || !tried[aff.uid] {
				if e, exists := p.byUID[aff.uid]; exists && p.servesTierLocked(e, model, wantMax, now) {
					// 临期压制：若存在明显更早到期的健康账号，放弃粘性改绑。
					// 只按到期时间判定，不掺积分/UID —— 规则①优先于缓存收益。
					if best := p.bestByRuleLocked(tried, now, model, wantMax); expirePressure(best, e) {
						p.affinity[sessionKey] = affinityEntry{uid: best.a.UID, lastSeen: now}
						best.lastUsed = now
						return best.a
					}
					aff.lastSeen = now
					p.affinity[sessionKey] = aff
					e.lastUsed = now
					return e.a
				}
			}
		}
	}

	// 2. 无粘性绑定或原账号已不可用/已满载，走三因子规则序（非加权）与防惊群短名单调度
	best := p.pickBestCandidateLocked(tried, now, model, wantMax)
	if best == nil {
		return nil
	}

	// 3. 记录新的会话粘性绑定
	if sessionKey != "" {
		p.affinity[sessionKey] = affinityEntry{
			uid:      best.a.UID,
			lastSeen: now,
		}
		// 惰性清理过期会话
		if len(p.affinity) > 500 {
			for k, v := range p.affinity {
				if now.Sub(v.lastSeen) > p.affinityTTL {
					delete(p.affinity, k)
				}
			}
		}
	}

	return best.a
}

// PickWork 返回 healthyWork 中 work_credits 最多的账号；无可用返回 nil。
func (p *Pool) PickWork() *auth.Auth {
	return p.PickWorkExcluding(nil)
}

// PickWorkExcluding 返回 healthyWork 中未被排除的账号。
// 调度策略：优先选择可用 work_credits 最多的账号；
// 若所有账号 work_credits 均为 0（如尚未探测），仍选择首个健康账号以供探测与请求。
func (p *Pool) PickWorkExcluding(tried map[string]bool) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	var best *entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !e.healthyWork(now) {
			continue
		}
		if best == nil || e.workCredits > best.workCredits || (e.workCredits == best.workCredits && uid < best.a.UID) {
			best = e
		}
	}
	if best == nil {
		return nil
	}
	return best.a
}

// PickWorkAffinity 针对 Work 通道实现会话粘性调度。
func (p *Pool) PickWorkAffinity(sessionKey string, tried map[string]bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()

	if sessionKey != "" {
		workKey := "work:" + sessionKey
		if aff, ok := p.affinity[workKey]; ok {
			if tried == nil || !tried[aff.uid] {
				if e, exists := p.byUID[aff.uid]; exists && e.healthyWork(now) {
					aff.lastSeen = now
					p.affinity[workKey] = aff
					return e.a
				}
			}
		}
	}

	var best *entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !e.healthyWork(now) {
			continue
		}
		if best == nil || e.workCredits > best.workCredits || (e.workCredits == best.workCredits && uid < best.a.UID) {
			best = e
		}
	}
	if best == nil {
		return nil
	}

	if sessionKey != "" {
		p.affinity["work:"+sessionKey] = affinityEntry{
			uid:      best.a.UID,
			lastSeen: now,
		}
	}

	return best.a
}

// SetWorkCredits 更新账号 Work 通道积分余额。
func (p *Pool) SetWorkCredits(uid string, credits float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.workCredits = credits
		// 若余额充足以且因余额耗尽处于冷却中，自动解冻
		if credits > 0 && e.workReason == "work_credits 余额不足" {
			e.workUntil = time.Time{}
			e.workReason = ""
		}
	}
	p.saveLocked()
}

// GetWorkCredits 获取账号 Work 通道积分余额。
func (p *Pool) GetWorkCredits(uid string) float64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.workCredits
	}
	return 0
}

// CooldownWork 冷却账号 Work 通道至 now+d。
func (p *Pool) CooldownWork(uid string, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.workUntil = time.Now().Add(d)
		e.workReason = reason
		e.workErrCount = 0
	}
	p.saveLocked()
}

// NoteWorkError 记录一次 Work 请求错误；达到 threshold 自动冷却 d 时长。
func (p *Pool) NoteWorkError(uid string, threshold int, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.workErrCount++
		if e.workErrCount >= threshold {
			e.workUntil = time.Now().Add(d)
			e.workReason = "consecutive work errors"
			e.workErrCount = 0
		}
	}
	p.saveLocked()
}

// NoteWorkSuccess Work 成功请求重置错误计数。
func (p *Pool) NoteWorkSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.workErrCount = 0
	}
}

// SetNearestExpire 更新账号名下最早到期的未用完权益包时间（Unix 秒）。
// 0 表示尚未探测（或名下已无未用完的包），排序时按 unknownExpire 排最后。
// 数据源：upstream.PackList（已按 expire_at 升序），调用方取第一个 remain>0 的包。
func (p *Pool) SetNearestExpire(uid string, expireAt int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.nearestExpire = expireAt
	}
	// 上游派生数据但必须落盘：规则①（最早过期优先）的唯一排序键，
	// 不落盘重启即清零 → 规则①失效退化规则②（2026-10-16 事故根因）。
	// 保活：启动即探测 + 每小时探测循环 + 每日签到轮三重刷新。
	p.saveLocked()
}

// NearestExpire 返回账号当前的最早到期时间（0 表示未探测）。
func (p *Pool) NearestExpire(uid string) int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.nearestExpire
	}
	return 0
}

// SetPacks 全量替换账号积分包账本（数据源 upstream.PackList，已按 expire_at 升序）。
// 同步重算 credits（各包 remain 合计，实测与上游总额一致）与 nearestExpire
// （最早到期的未用完包；名下无未用完包置 0）。每小时探测轮的全量校正入口。
func (p *Pool) SetPacks(uid string, packs []PackState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	e.packs = packs
	var total int64
	e.nearestExpire = 0
	for _, pk := range packs {
		rem := pk.Limit - pk.Used
		if rem <= 0 {
			continue
		}
		total += rem
		if e.nearestExpire == 0 || pk.ExpireAt < e.nearestExpire {
			e.nearestExpire = pk.ExpireAt
		}
	}
	e.credits = total
	p.saveLocked()
}

// Packs 返回账号本地包账本副本（未同步过返回 nil）。
func (p *Pool) Packs(uid string) []PackState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok && len(e.packs) > 0 {
		out := make([]PackState, len(e.packs))
		copy(out, e.packs)
		return out
	}
	return nil
}

// ApplyUsageRemain 流内记账（2026-10-16 定案）：notify_usage 账单事件的扣费后余额。
// delta = 旧额 − 新额，按临期优先从本地包账本 FIFO 扣减（与上游扣法一致，已实测）；
// 账本缺失或对不平时只更新总额，漂移交给每小时探测轮校正 —— 绝不影响请求主流程。
func (p *Pool) ApplyUsageRemain(uid string, remain float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	newTotal := int64(math.Round(remain))
	delta := e.credits - newTotal
	if delta < 0 {
		delta = 0 // 涨额（签到/加包）不在此处理，交探测轮全量同步
	}
	// 每日额度累计（只计实际消耗，仅当限额开启）。
	// 跨重启持久化：state.json 里存当日日期 + 已用积分。
	if p.dailyLimit > 0 && delta > 0 {
		today := chinaDay(time.Now())
		if p.dailyDate != today {
			p.dailyDate = today
			p.dailyUsed = 0
		}
		p.dailyUsed += delta
	}
	if len(e.packs) > 0 && delta > 0 {
		ps := make([]PackState, len(e.packs))
		copy(ps, e.packs)
		sort.Slice(ps, func(i, j int) bool { return ps[i].ExpireAt < ps[j].ExpireAt })
		left := delta
		for i := range ps {
			if left <= 0 {
				break
			}
			rem := ps[i].Limit - ps[i].Used
			if rem <= 0 {
				continue
			}
			take := rem
			if take > left {
				take = left
			}
			ps[i].Used += take
			left -= take
		}
		e.packs = ps
		e.nearestExpire = 0
		for _, pk := range ps {
			if pk.Limit-pk.Used <= 0 {
				continue
			}
			if e.nearestExpire == 0 || pk.ExpireAt < e.nearestExpire {
				e.nearestExpire = pk.ExpireAt
			}
		}
	}
	e.credits = newTotal
	p.saveLocked()
}

// SetCredits 更新账号积分。
func (p *Pool) SetCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = credits
	}
	p.saveLocked()
}

// Cooldown 冷却账号至 now+d。
func (p *Pool) Cooldown(uid string, kind CoolKind, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.until = time.Now().Add(d)
		e.reason = reason
		e.errCount = 0
	}
	p.saveLocked()
}

// Disable 永久禁用（session 失效），需人工重登后手工恢复或文件替换。
func (p *Pool) Disable(uid, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.disabled = true
		e.reason = reason
	}
	p.saveLocked()
}

// ReenableIfCredits 签到后解冻：仅当 remain > 0 且账号处于冷却（非禁用）时恢复。
func (p *Pool) ReenableIfCredits(uid string, remain int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = remain
		if remain > 0 && !e.disabled {
			e.until = time.Time{}
			e.reason = ""
			e.errCount = 0
		}
	}
	p.saveLocked()
}

// NoteError 记录一次错误；达到 threshold 自动冷却 d 时长。
func (p *Pool) NoteError(uid string, threshold int, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.errCount++
		if e.errCount >= threshold {
			e.until = time.Now().Add(d)
			e.reason = "consecutive errors"
			e.errCount = 0
		}
	}
	p.saveLocked()
}

// NoteSuccess 成功请求重置错误计数。
func (p *Pool) NoteSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.errCount = 0
	}
}

// Status 查询单账号状态。
func (p *Pool) Status(uid string) (Status, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return Status{}, false
	}
	return p.statusOf(uid, e), true
}

// AuthByUID 返回账号的完整凭证（给调度器/运维接口用）。
func (p *Pool) AuthByUID(uid string) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.a
	}
	return nil
}

// List 返回所有账号状态（按 UID 排序，稳定输出）。
func (p *Pool) List() []Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	uids := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	out := make([]Status, 0, len(uids))
	for _, uid := range uids {
		out = append(out, p.statusOf(uid, p.byUID[uid]))
	}
	return out
}

func (p *Pool) statusOf(uid string, e *entry) Status {
	now := time.Now()
	nick := ""
	if e.a != nil {
		nick = e.a.Nickname
	}
	return Status{
		UID:         uid,
		Nickname:    nick,
		Credits:     e.credits,
		WorkCredits: e.workCredits,
		// NearestExpire 仅作观测/排障用（0 表示未探测）
		NearestExpire: e.nearestExpire,
		Cooling:       !e.until.IsZero() && now.Before(e.until),
		Until:         e.until,
		Reason:        e.reason,
		WorkCooling:   !e.workUntil.IsZero() && now.Before(e.workUntil),
		WorkUntil:     e.workUntil,
		WorkReason:    e.workReason,
		Disabled:      e.disabled,
		Enabled:       e.enabled,
		ErrCount:      e.errCount,
		InFlight:      e.inFlight,
		SuccessCount:  e.successCount,
		ErrTotal:      e.errTotal,
		LastSuccess:   e.lastSuccess,
		LastErr:       e.lastErr,
	}
}

// ---------------------------------------------------------------------------
// 持久化
// ---------------------------------------------------------------------------

func (p *Pool) load() {
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return
	}
	var sf stateFile
	if json.Unmarshal(raw, &sf) != nil {
		return
	}
	p.dailyDate = sf.DailyDate
	p.dailyUsed = sf.DailyUsed
	for uid, s := range sf.Accounts {
		enabled := true // 旧文件无 enabled 字段 → 默认启用，向后兼容
		if s.Enabled != nil {
			enabled = *s.Enabled
		}
		wc := 0.0
		if s.WorkCredits != nil {
			wc = *s.WorkCredits
		}
		p.byUID[uid] = &entry{
			a:                 &auth.Auth{UID: uid}, // placeholder，Add 时会换成完整凭证
			credits:           s.Credits,
			workCredits:       wc,
			nearestExpire:     s.NearestExpire,
			packs:             s.Packs,
			disabled:          s.Disabled,
			enabled:           enabled,
			reason:            s.Reason,
			until:             s.Until,
			workReason:        s.WorkReason,
			workUntil:         s.WorkUntil,
			checkinGen:        s.CheckinGen,
			checkinRetryAfter: s.CheckinRetryAfter,
			checkinRetryCount: s.CheckinRetryCount,
		}
	}
}

func (p *Pool) saveLocked() {
	if p.stateFp == "" {
		return
	}
	sf := stateFile{Accounts: map[string]stateEntry{}}
	sf.DailyDate = p.dailyDate
	sf.DailyUsed = p.dailyUsed
	for uid, e := range p.byUID {
		se := stateEntry{
			Credits:           e.credits,
			NearestExpire:     e.nearestExpire,
			Packs:             e.packs,
			Disabled:          e.disabled,
			Reason:            e.reason,
			Until:             e.until,
			WorkReason:        e.workReason,
			WorkUntil:         e.workUntil,
			CheckinGen:        e.checkinGen,
			CheckinRetryAfter: e.checkinRetryAfter,
			CheckinRetryCount: e.checkinRetryCount,
		}
		if e.workCredits > 0 {
			wc := e.workCredits
			se.WorkCredits = &wc
		}
		// 仅在软关闭时写 enabled=false；默认 true 用 omitempty 省略，旧版本读为 true。
		if !e.enabled {
			f := false
			se.Enabled = &f
		}
		sf.Accounts[uid] = se
	}
	raw, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(p.stateFp); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := p.stateFp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, p.stateFp)
}

// ---------------------------------------------------------------------------
// 签到设备轮换（9074 自愈）
//
// 9074「当前参与用户太多」实为设备号被风控标记（2026-09-29 实测）：
// auths 里合成的 deviceId 恒定被拒，换按 UID 派生的设备号后连败 32 / 37 次的
// 账号首发即中。因此 9074 的处理不是等待重试，而是**换代换设备号**。
// 代数只增不减，持久化于 state.json；退避用 wall-clock，重启不丢。
// Source: 240xu/trae2api-more ← autumnsentiment/Trae2api-cn @ c698b19
// ---------------------------------------------------------------------------

const (
	checkinRetryBase    = time.Minute // 60s 起步
	checkinRetryExpCap  = 3           // 左移上限 → 480s 封顶
	checkinRetryMaxBack = time.Hour
)

// checkinBackoff 返回第 count 次 9074 后的等待时长（count 从 0 起）：
// 60s → 120s → 240s → 480s → … 封顶 480s。
func checkinBackoff(count int) time.Duration {
	shift := count
	if shift > checkinRetryExpCap {
		shift = checkinRetryExpCap
	}
	d := checkinRetryBase << shift
	if d > checkinRetryMaxBack {
		d = checkinRetryMaxBack
	}
	return d
}

// CheckinGeneration 返回账号当前签到设备轮换代数（未轮换过为 0）。
func (p *Pool) CheckinGeneration(uid string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.checkinGen
	}
	return 0
}

// BumpCheckinGeneration 9074 后把换代 +1 并持久化，返回新代数。
// 下轮签到用新代数派生出全新的设备号。
func (p *Pool) BumpCheckinGeneration(uid string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return 0
	}
	e.checkinGen++
	p.saveLocked()
	return e.checkinGen
}

// NoteCheckinRateLimited 记录一次 9074，返回可重试时刻（退避递增）。
func (p *Pool) NoteCheckinRateLimited(uid string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return time.Time{}
	}
	after := time.Now().Add(checkinBackoff(e.checkinRetryCount))
	e.checkinRetryAfter = after
	e.checkinRetryCount++
	p.saveLocked()
	return after
}

// CheckinRetryAfter 返回 9074 退避截止时刻（零值表示不在退避窗口内）。
func (p *Pool) CheckinRetryAfter(uid string) time.Time {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.checkinRetryAfter
	}
	return time.Time{}
}

// NoteCheckinChecked 签到成功或今日已签：清退避计数，**保留代数**
// （当前设备号既然可用就用下去，只在被标记时才换代）。
func (p *Pool) NoteCheckinChecked(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.checkinRetryAfter = time.Time{}
		e.checkinRetryCount = 0
	}
	p.saveLocked()
}

// Credits 返回账号当前积分总额（本地账本合计或最近一次外部注入值）。
func (p *Pool) Credits(uid string) int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.credits
	}
	return 0
}
