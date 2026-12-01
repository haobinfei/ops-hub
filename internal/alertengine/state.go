package alertengine

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Status 一次评估后的告警状态。
type Status string

const (
	// StatusInactive 条件不满足且之前也没在 firing：什么都不用做
	StatusInactive Status = "inactive"
	// StatusPending 条件满足但未满 for
	StatusPending Status = "pending"
	// StatusFiring 已在 firing（不是首次）：不重复发事件
	StatusFiring Status = "firing"
	// StatusFired 刚刚从 pending 转入 firing：**需要发一条 firing 事件**
	StatusFired Status = "fired"
	// StatusRecovering 条件已不满足，但还没满 recover 时长：**不发事件**。
	// 用来防"指标抖一下工单就关了又重开"——抖动回来会回到 firing，
	// 而且因为从未真正恢复过，不会再发一条 firing。
	StatusRecovering Status = "recovering"
	// StatusResolved 刚满 recover 时长：**需要发一条 resolved 事件**
	StatusResolved Status = "resolved"
)

// StateStore for 状态存储（Redis）。
//
// 为什么不用内存：多副本 + 滚动更新时，内存计时会跟着 Pod 一起消失，
// `for: 5m` 的规则每次发布都要重新等 5 分钟。放 Redis 后，分片怎么变
// 都不丢——因为 key 只由 rule + fingerprint 决定，不绑副本。
type StateStore struct {
	rdb *redis.Client
}

func NewStateStore(rdb *redis.Client) *StateStore { return &StateStore{rdb: rdb} }

// stateTTL 活跃状态的过期时间（24 小时）。
//
// 之前的写法是 TTL = for*3 + 60s 且**只在创建时设置**，for=0 的规则 60 秒后
// 就过期了——下一轮评估发现 key 不在，重新计时并再发一次 firing。
// 影子模式下实测：自检规则每 60 秒重复触发一条。
//
// 现在的语义：**每次评估都续期**，只有"规则被删、不再评估"才会在 24 小时后
// 自然过期（孤儿兜底）。活跃告警不该因为 TTL 而断开。
const stateTTL = 24 * time.Hour

// forLua 原子地「读 → 判 → 写」，并返回是否发生了状态转换。
//
// 必须原子：滚动更新交接期新旧副本可能同时评估同一条规则（hash 分片在
// 副本数变化时会重分配），非原子实现会把 active_at 反复重置，for 永远
// 走不完。
//
// 每轮都发事件是不行的：3 分钟的 for、30 秒一轮，会发 6 遍。所以脚本
// 区分 "fired"（刚转）和 "firing"（持续中）。
var forLua = redis.NewScript(`
local satisfied = ARGV[3] == '1'
local now      = tonumber(ARGV[1])
local forMs    = tonumber(ARGV[2])
local ttl      = ARGV[4]
local recovery = tonumber(ARGV[5])

-- 每次评估都刷新 last_eval：这是"这条状态还有没有人在看"的唯一证据。
-- 没有它就无法区分"告警一直烧着"和"负责它的副本早就没了、状态冻在最后一刻"。
-- 只在状态转换时写事件留痕是分不出这两种的（事件表的 firing 永久保留）。
redis.call('HSET', KEYS[1], 'last_eval', ARGV[1])

local state = redis.call('HGET', KEYS[1], 'state')

if not satisfied then
  -- 已在 firing：进入 recovering（recovery=0 则立即恢复）
  if state == 'firing' then
    if recovery == 0 then
      redis.call('DEL', KEYS[1])
      return 'resolved'
    end
    redis.call('HSET', KEYS[1], 'state', 'recovering', 'recover_at', ARGV[1])
    redis.call('PEXPIRE', KEYS[1], ttl)
    return 'recovering'
  end
  -- 已在 recovering：够时长才真恢复
  if state == 'recovering' then
    local recoverAt = redis.call('HGET', KEYS[1], 'recover_at')
    if recoverAt and now - tonumber(recoverAt) >= recovery then
      redis.call('DEL', KEYS[1])
      return 'resolved'
    end
    redis.call('PEXPIRE', KEYS[1], ttl)
    return 'recovering'
  end
  -- pending 或不存在：从未稳定满足过，直接清掉（不产生 resolved）
  redis.call('DEL', KEYS[1])
  return 'inactive'
end

-- 条件满足
if state == 'recovering' then
  -- 抖动回来：回到 firing，**不发事件**（对外从未恢复过）
  redis.call('HSET', KEYS[1], 'state', 'firing')
  redis.call('HDEL', KEYS[1], 'recover_at')
  redis.call('PEXPIRE', KEYS[1], ttl)
  return 'firing'
end

local activeAt = redis.call('HGET', KEYS[1], 'active_at')
if not activeAt then
  redis.call('HSET', KEYS[1], 'active_at', ARGV[1], 'state', 'pending')
  redis.call('PEXPIRE', KEYS[1], ttl)
  if forMs == 0 then
    redis.call('HSET', KEYS[1], 'state', 'firing')
    return 'fired'
  end
  return 'pending'
end

-- 每轮都续期：TTL 只用于清理被删除规则的孤儿状态
redis.call('PEXPIRE', KEYS[1], ttl)

if now - tonumber(activeAt) >= forMs then
  local prev = redis.call('HGET', KEYS[1], 'state')
  redis.call('HSET', KEYS[1], 'state', 'firing')
  if prev ~= 'firing' then return 'fired' end
  return 'firing'
end
return 'pending'
`)

// Update 更新一条 series 的 for 状态。
func (s *StateStore) Update(ctx context.Context, ruleID, fingerprint string, satisfied bool,
	forDur, recoverDur time.Duration) (Status, error) {
	key := stateKey(ruleID, fingerprint)
	nowMs := time.Now().UnixMilli()
	forMs := forDur.Milliseconds()
	sat := "0"
	if satisfied {
		sat = "1"
	}
	res, err := forLua.Run(ctx, s.rdb, []string{key},
		nowMs, forMs, sat, stateTTL.Milliseconds(), recoverDur.Milliseconds()).Text()
	if err != nil {
		return "", fmt.Errorf("for 状态更新失败 rule=%s: %w", ruleID, err)
	}
	return Status(res), nil
}

// Reset 清掉一条规则的某个 series 状态。规则下线或被删除时调用。
func (s *StateStore) Reset(ctx context.Context, ruleID, fingerprint string) error {
	return s.rdb.Del(ctx, stateKey(ruleID, fingerprint)).Err()
}

// Exists 这个 series 是否还有状态。
//
// 对账用：DB 里挂着 firing、但这里返回 false，说明引擎已经不认得它了
// （Redis 丢过、TTL 到了、规则被删过），那条 firing 永远等不到 resolved。
func (s *StateStore) Exists(ctx context.Context, ruleID, fingerprint string) (bool, error) {
	n, err := s.rdb.Exists(ctx, stateKey(ruleID, fingerprint)).Result()
	if err != nil {
		return false, fmt.Errorf("读状态失败 rule=%s fp=%s: %w", ruleID, fingerprint, err)
	}
	return n > 0, nil
}

// SeedFiring 直接种一个 firing 状态（不做 for 判定）。
//
// 投递 resolved 失败时用：Lua 在返回 resolved 前已经把 key 删了，事件却没发出去，
// 下一轮会认为「从未触发过」直接 inactive —— resolved 永久丢失，库里那条 firing
// 就成了幽灵。种回去之后，下一轮条件不满足会重新走 firing→recovering→resolved。
func (s *StateStore) SeedFiring(ctx context.Context, ruleID, fingerprint string, recoverDur time.Duration) error {
	key := stateKey(ruleID, fingerprint)
	pipe := s.rdb.TxPipeline()
	pipe.HSet(ctx, key, "state", "firing", "last_eval", time.Now().UnixMilli())
	pipe.PExpire(ctx, key, stateTTL)
	if recoverDur > 0 {
		// 让下一轮立即进入 recovering 而不是重新等一遍 recover
		pipe.HSet(ctx, key, "recover_at", time.Now().Add(-recoverDur).UnixMilli())
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ActiveRuleIDs 当前 Redis 里有状态的规则 id 集合。
// 规则下线对账用：光是「新规则集里没有」还不够，得确认这条规则确实还留着状态。
func (s *StateStore) ActiveRuleIDs(ctx context.Context) (map[string]bool, error) {
	var cursor uint64
	out := map[string]bool{}
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, "alertengine:for:*", 500).Result()
		if err != nil {
			return nil, fmt.Errorf("扫描状态 key 失败: %w", err)
		}
		for _, k := range keys {
			// alertengine:for:<ruleID>:<fingerprint>
			rest := strings.TrimPrefix(k, "alertengine:for:")
			if i := strings.Index(rest, ":"); i > 0 {
				out[rest[:i]] = true
			}
		}
		cursor = next
		if cursor == 0 {
			return out, nil
		}
	}
}

// SeriesOf 某条规则当前所有有状态的 series（含不在活跃集合里的遗留 key）。
func (s *StateStore) SeriesOf(ctx context.Context, ruleID string) ([]string, error) {
	var cursor uint64
	var out []string
	prefix := "alertengine:for:" + ruleID + ":"
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, prefix+"*", 500).Result()
		if err != nil {
			return nil, fmt.Errorf("扫描规则状态失败 rule=%s: %w", ruleID, err)
		}
		for _, k := range keys {
			out = append(out, strings.TrimPrefix(k, prefix))
		}
		cursor = next
		if cursor == 0 {
			return out, nil
		}
	}
}

// ActiveSeries 该规则当前活跃的 series 指纹集合。
//
// 为什么需要这个集合：resolve 的判据是「上一轮有、这一轮没有」。Redis 里
// 每个 series 一个 key，光靠 SCAN 找上一轮的集合既慢又不可靠，所以额外维护
// 一个 set。
func (s *StateStore) ActiveSeries(ctx context.Context, ruleID string) (map[string]bool, error) {
	members, err := s.rdb.SMembers(ctx, seriesKey(ruleID)).Result()
	if err != nil {
		return nil, fmt.Errorf("读活跃 series 失败 rule=%s: %w", ruleID, err)
	}
	out := make(map[string]bool, len(members))
	for _, m := range members {
		out[m] = true
	}
	return out, nil
}

// SetActiveSeries 用本轮结果覆盖活跃集合。
//
// 用事务包住 DEL + SADD：中间崩溃会留下"集合为空但单个 key 还在"的
// 不一致状态——下一轮会重新填回来，不会导致误 resolve（因为 resolve 只在
// Update 返回 resolved 时才发，而 Update 的判断基于单个 key）。
func (s *StateStore) SetActiveSeries(ctx context.Context, ruleID string, cur map[string]bool, targets map[string]string, forDur time.Duration) error {
	key := seriesKey(ruleID)
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, key)
	// 对象标识跟着状态一起存。
	//
	// 为什么必须存这里：/firing 只从 Redis 读状态，而 target 以前只出现在
	// firing 事件留痕里——pending 的告警在库里没有任何记录，所以门户那些
	// "待触发"的行永远显示不出对象（实测同一规则一行 gateway、一行「—」）。
	// 存进同一个 hash，读状态时顺手就拿到了，不用多一次往返。
	for fp, t := range targets {
		if t == "" {
			continue
		}
		pipe.HSet(ctx, stateKey(ruleID, fp), "target", t)
	}
	if len(cur) > 0 {
		members := make([]any, 0, len(cur))
		for fp := range cur {
			members = append(members, fp)
		}
		pipe.SAdd(ctx, key, members...)
		// 集合也是孤儿兜底：规则被删后 set 会自己过期
		pipe.PExpire(ctx, key, forDur*3+2*time.Minute)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("写活跃 series 失败 rule=%s: %w", ruleID, err)
	}
	return nil
}

// seriesKey 前缀固定，避免和业务 Redis 里的 key 撞车（这个 Redis 是共享的）。
func seriesKey(ruleID string) string { return "alertengine:series:" + ruleID }

// ActiveState 一条 series 的当前状态（从 Redis 原始状态读出来的，不是事件推断）。
type ActiveState struct {
	RuleID      string
	Fingerprint string
	State       string // pending | firing | recovering
	// Target 对象标识（pod / service / instance），由评估时算出的标签推导。
	// 空表示这条 series 没有可识别的对象，或状态写入早于该字段（老数据）。
	Target   string
	ActiveAt time.Time
	LastEval time.Time // 最后一次评估时间；零值表示老数据没有这个字段
}

// ActiveStates 全量活跃状态（pending/firing/recovering），跨分片。
//
// 为什么是 SCAN 全表而不是按规则逐条查：任何副本读的都是同一个 Redis，
// key 只由 rule+fingerprint 决定、不绑副本，所以**随便哪个副本都能拿到全局视图**。
// 这对门户很关键——它只会打到 alertd service 后面的某一个 Pod（headless），
// 逐副本问是问不全的。
//
// 量级很小（规则数 × 命中 series 数），limit 只是防止异常情况下被拖死。
func (s *StateStore) ActiveStates(ctx context.Context, limit int) ([]ActiveState, error) {
	var cursor uint64
	out := make([]ActiveState, 0, 32)
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, "alertengine:for:*", 500).Result()
		if err != nil {
			return nil, fmt.Errorf("扫描活跃状态失败: %w", err)
		}
		if len(keys) > 0 {
			pipe := s.rdb.Pipeline()
			cmds := make([]*redis.MapStringStringCmd, len(keys))
			for i, k := range keys {
				cmds[i] = pipe.HGetAll(ctx, k)
			}
			if _, err := pipe.Exec(ctx); err != nil {
				return nil, fmt.Errorf("读取活跃状态失败: %w", err)
			}
			for i, k := range keys {
				ruleID, fp, ok := ParseStateKey(k)
				if !ok {
					continue
				}
				m := cmds[i].Val()
				state := m["state"]
				// inactive 没意义；空 state 是脚本刚写 last_eval、还没来得及定状态
				if state != "pending" && state != "firing" && state != "recovering" {
					continue
				}
				out = append(out, ActiveState{
					RuleID: ruleID, Fingerprint: fp, State: state,
					Target:   m["target"],
					ActiveAt: msToTime(m["active_at"]),
					LastEval: msToTime(m["last_eval"]),
				})
				// limit <= 0 表示不限。原来写成 len(out) >= limit，传 0 时
				// 第一次就成立、直接返回空列表 —— 对账传 0 想拿全量，
				// 结果一条都扫不到，反向对账静默失效。
				if limit > 0 && len(out) >= limit {
					return out, nil
				}
			}
		}
		cursor = next
		if cursor == 0 {
			return out, nil
		}
	}
}

// ParseStateKey 拆 alertengine:for:<ruleID>:<fingerprint>。
//
// 单独抽出来是因为它和写入侧（stateKey）是一对隐式契约：改了格式必须两处一起改，
// 而这里能直接单测，不必连 Redis。
func ParseStateKey(k string) (ruleID, fingerprint string, ok bool) {
	const prefix = "alertengine:for:"
	if !strings.HasPrefix(k, prefix) {
		return "", "", false
	}
	rest := k[len(prefix):]
	i := strings.Index(rest, ":")
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// msToTime 毫秒时间戳 → time；缺失/非法返回零值（调用方据此判断"老数据"）。
func msToTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(n)
}

// stateKey 同上。
func stateKey(ruleID, fingerprint string) string {
	return "alertengine:for:" + ruleID + ":" + fingerprint
}

// Fingerprint 由 label set 算稳定指纹。
//
// 排序后哈希：同一条告警在不同轮次、不同副本上必须得到同一个值，
// 否则 for 计时会被打散成多条。label 值里如果有会变的东西（pod 名带
// 随机后缀），指纹就不稳定——那是规则写法的问题，见 README。
func Fingerprint(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
		b.WriteByte('\x1f')
	}
	// FNV-1a 64：不需要密码学强度，只要稳定且分布均匀
	var h uint64 = 14695981039346656037
	for i := 0; i < len(b.String()); i++ {
		h ^= uint64(b.String()[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("%016x", h)
}
