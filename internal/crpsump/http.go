package crpsump

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------- 状态快照缓存 (提前读取: 打开页面即有数据) ----------------
//
// bitbang 读一轮完整状态需数百毫秒, iframe 首次打开时前端第一个请求等待明显。
// 后台协程周期刷新快照, /api/status 直接回缓存 (数据最多旧一个刷新周期);
// 快照未就绪 (刚启动/连续失败) 时回退实时读取, 保持旧行为。
// 刷新与请求共用总线锁, 串行化无竞争; 缓存也降低了多客户端轮询的总线压力。

const (
	StatusRefreshInterval  = 3 * time.Second  // 快照后台刷新周期
	StatusSnapshotStaleAge = 15 * time.Second // 整份快照超过此时长未刷新 → stale=true
	FieldStaleAge          = 15 * time.Second // 单字段超过此时长未成功读到 → 过期, 不再补齐/不采信
)

var (
	statusMu   sync.Mutex
	statusSnap map[string]any
	statusTs   time.Time
	// refreshMu 串行化整轮刷新 (读取→合并→发布→复位决策)。
	// 定时刷新与告警触发的刷新若交错, 较旧的一轮可能在新一轮发布后覆盖它,
	// 把新故障回退成旧状态 (asura 评审项)。
	refreshMu sync.Mutex
	// configMu 串行化 GPIO 配置改动 (/api/config + /api/detect), 防止并发请求下
	// A 请求写 alert=Pin21 但在 monitor 启动前被 B 请求覆盖成 Pin22, 最终磁盘存 Pin22
	// 但 monitor 仍在采 Pin21 —— 配置与监控采样不一致 (asura 二审)。
	configMu sync.Mutex
	// bootStatus* 启动期快照未就绪时的回退结果缓存: 每个刷新周期最多做一次实时读,
	// 避免电源未接时每个 HTTP 轮询都触发一整轮 bitbang (asura 评审项)。
	bootStatusMu   sync.Mutex
	bootStatusSnap map[string]any
	bootStatusTs   time.Time
	// fanSnapRefresh: 风扇设置后的延后快照刷新进行中标记 (防连点堆积 goroutine)
	fanSnapRefresh atomic.Bool
	// statusFailCount: 连续刷新失败计数, 达 busResetAfterFails 后自动复位 PMBus 从机
	// —— 防止压力测试/GC 长暂停等导致 bitbang 时序崩后从机状态机卡死、永久读不到数据
	statusFailCount    atomic.Int32
	busResetAfterFails = 3 // 3 次失败 ≈ 9 秒
)

// busResetHook 单测替身: 非 nil 时 refreshStatusSnapshot 用它代替 Bus.busReset,
// 便于设备无关地验证"连续失败达阈值后自动复位"行为, 不触碰真实 GPIO。
var busResetHook atomic.Pointer[func(b *Bus) error]

func setBusResetHook(fn func(b *Bus) error) {
	if fn == nil {
		busResetHook.Store(nil)
		return
	}
	busResetHook.Store(&fn)
}

// fieldFresh 按字段记录最后一次成功读取的时间戳 (区别于整份快照的 statusTs)。
// 修复点: 旧实现只要 VIN/VOUT/IOUT 任一可读就刷新整份快照时间, mergeSnapshot 又把
// 上一轮值无限期带到下一轮, snapshotOK 把过期 VOUT 当正常 → 页面可长期显示正常且
// 不标过期。现在每个字段独立记时: 过期字段不再由旧值补齐 (显式置空), 健康判断也
// 只采信新鲜值。
var fieldFresh = struct {
	sync.Mutex
	ts map[string]time.Time
}{ts: make(map[string]time.Time)}

// markFieldFresh 记录某字段本轮读取成功 (仅在 readAll 读到非空值时调用)。
func markFieldFresh(key string) {
	fieldFresh.Lock()
	fieldFresh.ts[key] = time.Now()
	fieldFresh.Unlock()
}

// fieldIsFresh 判断某字段是否在有效期内被成功读到过。
func fieldIsFresh(key string, now time.Time) bool {
	fieldFresh.Lock()
	t, ok := fieldFresh.ts[key]
	fieldFresh.Unlock()
	return ok && !t.IsZero() && now.Sub(t) <= FieldStaleAge
}

// resetFieldFresh 清空字段新鲜度记录 (仅测试用, 避免跨用例污染)。
func resetFieldFresh() {
	fieldFresh.Lock()
	fieldFresh.ts = make(map[string]time.Time)
	fieldFresh.Unlock()
}

// refreshStatusSnapshot 立即读一轮并更新快照 (风扇切换后调用, 消除缓存滞后跳动)。
// 连续失败达 busResetAfterFails 次时自动调 busReset 复位 PMBus 从机状态机,
// 防止 bitbang 时序崩后从机卡在中间状态、永久读不到数据。
// 注意: busReset 本身也依赖 time.Sleep 做时序, 高 CPU 负载下也会失败 ——
// 失败时不清零计数, 下一轮刷新还会累计到阈值再 try, 直到真的复位成功为止。
func refreshStatusSnapshot(bus *Bus) {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	snap := readAll(bus)
	// 核心遥测 (VIN/VOUT/IOUT) 一个都读不到 → 视为整轮失败 (总线无响应), 保留旧快照
	// 并累计失败计数触发自动复位; 只有个别字段读失败时合并上一份快照补齐 (见 mergeSnapshot)。
	// 注意: 成功只代表总线有响应, 单字段是否新鲜由 fieldFresh 独立判断, snapshotOK 不采信过期值。
	if snap != nil && snap["error"] == nil && coreReadable(snap) {
		now := time.Now()
		statusMu.Lock()
		prev := statusSnap
		statusMu.Unlock()
		snap = mergeSnapshot(prev, snap, now)
		snap["ok"] = snapshotOK(snap, now)
		// 每轮只算一次首次缺失: unknown_fields 直接复用, stale_fields 传入合并,
		// 避免重复加锁/分配/排序 (asura 评审项)。
		missing := firstMissingStatusRegs(snap)
		snap["unknown_fields"] = missing
		snap["stale_fields"] = staleFieldListWithMissing(snap, now, missing)
		statusFailCount.Store(0) // 总线有响应 → 不是总线卡死, 复位计数清零
		statusMu.Lock()
		statusSnap = snap
		statusTs = now
		statusMu.Unlock()
		return
	}
	// 未配置 (gpio-not-configured) 或硬件不可用的总线不做失败计数与自动复位 ——
	// busReset 会驱动 GPIO, 对未配置主机复位等于无谓地周期性触碰硬件 (coderabbit 评审项)。
	// 只对已配置且硬件可用、但核心遥测连续读失败的总线做恢复。
	if !bus.isConfigured() || !bus.isOK() {
		return
	}
	// 失败: 计数 +1, 达到阈值则尝试复位
	fails := statusFailCount.Add(1)
	if int(fails) >= busResetAfterFails {
		var busErr error
		if h := busResetHook.Load(); h != nil {
			busErr = (*h)(bus)
		} else {
			busErr = bus.busReset()
		}
		if busErr != nil {
			Logf("status: 连续 %d 次刷新失败, 自动 busReset 也失败 (高负载时序崩), 计数不清零继续重试: %v", fails, busErr)
			// 失败不清零 —— 让下一轮刷新 (3s 后) 还能达到阈值继续 try
		} else {
			Logf("status: 连续 %d 次刷新失败, 自动 busReset 复位 PMBus 从机", fails)
			statusFailCount.Store(0) // 只有复位成功才清零
		}
	}
}

// coreReadable 判断这一轮是否至少读到了核心遥测 (任一非空)。
// 全为空说明总线整轮失效, 不能当作"部分丢帧"去合并旧值, 否则数据会永久冻结。
func coreReadable(snap map[string]any) bool {
	for _, k := range []string{"vin", "vout", "iout"} {
		if snap[k] != nil {
			return true
		}
	}
	return false
}

// mergeSnapshot 用上一份快照补齐本轮读失败 (值为 nil) 的字段, 但只携带仍在有效期内的旧值。
// 偶发丢帧 (1~2 轮) 补齐上一轮值避免前端看到 null; 超过 FieldStaleAge 仍读不到的字段不再
// 补齐 (保持 nil = 显式缺失), 防止旧值被无限期携带、把过期数据当正常。
// status_regs 的每个原始字节按各自寄存器新鲜度独立补齐; warn/fault 为锁存位, 本轮读到什么就是什么。
func mergeSnapshot(prev, cur map[string]any, now time.Time) map[string]any {
	if prev == nil {
		return cur
	}
	// 本轮 STATUS_WORD 是否有效必须在旧值回填前判定:
	// backfill 循环 (lines 178-188) 会把 prev.status_raw 回填到 cur, 若本轮 STATUS_WORD
	// 读失败 (cur.status_raw=nil), 回填后 cur.status_raw 就成了上一轮的旧字符串, 会让
	// 后续 preserveLatchedStatus 的 swOK 判定误为 true → summary 故障被吞。
	// readAll 只在 sw != nil && !statusWordGarbage 时才给 status_raw 赋非 nil 值,
	// 所以 cur["status_raw"] 是否为 nil 就是本轮 STATUS_WORD 有效性的准确信号。
	swOK := cur["status_raw"] != nil
	for k, v := range cur {
		if v == nil && !derivedSnapshotKeys[k] {
			// vout_measured 与展示用 vout 共用同一份实测新鲜度 (READ_VOUT 的时间戳)
			freshKey := k
			if k == "vout_measured" {
				freshKey = "vout"
			}
			if pv, ok := prev[k]; ok && pv != nil && fieldIsFresh(freshKey, now) {
				cur[k] = pv
			}
		}
	}
	// 派生字段 (效率/功率因数/推算电压电流) 不单独回填旧值, 必须用合并后的基础遥测
	// 重新计算 —— 否则会出现 pin=200W 而 pout/efficiency 仍是上一轮 80W 的自相矛盾快照,
	// 与公开的效率公式不一致 (coderabbit 评审项)。输入不完整时置空。
	recomputeDerived(cur)
	if cr, ok := cur["status_regs"].(map[string]any); ok {
		if pr, ok2 := prev["status_regs"].(map[string]any); ok2 {
			// 本轮读失败的寄存器 (原始字节为 nil, 补齐前判断)。
			failed := make(map[string]bool)
			for name, key := range statusRegKeys {
				if cr[key] == nil {
					failed[name] = true
				}
			}
			// swOK 在回填循环前已计算 (函数体顶部), 直接用。
			// 传给 preserveLatchedStatus 控制 summary 条目的锁存行为:
			//   - swOK=true (STATUS_WORD 本轮有效) → 不保留上一轮 summary 条目, 让当前结果决定
			//   - swOK=false (STATUS_WORD 本轮无效) → 保留上一轮 summary 条目, 否则摘要故障会被吞掉
			// 这样"上一轮 summary_other, 本轮 STATUS_WORD=0x0000"就会正确清零 summary_other,
			// 而不是永远锁存 (asura 六审)。
			// 读失败的寄存器保留其上一轮已锁存的 fault/warn 位: 锁存故障不应因单次读失败
			// 就被清除显示 (只有成功读到该寄存器且位清零才清除), 否则持续的单寄存器读失败
			// 会掩盖真实故障 (coderabbit 评审项)。
			preserveLatchedStatus(cr, pr, failed, swOK)
			// 再按各自寄存器新鲜度补齐原始字节 (不用整组时间):
			// 某寄存器本轮读失败但仍在有效期内 → 带上一轮值避免前端 null;
			// 超过有效期仍读不到 → 保持 nil (未知), 不被其它寄存器的新鲜度"带活"。
			for name, key := range statusRegKeys {
				if cr[key] == nil {
					if pv, ok3 := pr[key]; ok3 && pv != nil && fieldIsFresh(statusRegFreshKey(name), now) {
						cr[key] = pv
					}
				}
			}
		}
	}
	return cur
}

// derivedSnapshotKeys 是由基础遥测算出的派生字段, 不参与旧值回填。
var derivedSnapshotKeys = map[string]bool{
	"efficiency": true, "vout_calc": true, "iin_calc": true, "pf": true,
}

// recomputeDerived 用当前 (已合并的) 基础遥测重算派生字段; 所需输入缺失时置空。
// 与 readAll 中的公式保持一致, 保证快照内部自洽。
func recomputeDerived(s map[string]any) {
	num := func(k string) (float64, bool) {
		v, ok := s[k].(float64)
		return v, ok
	}
	pin, hasPin := num("pin")
	pout, hasPout := num("pout")
	iout, hasIout := num("iout")
	vin, hasVin := num("vin")
	iin, hasIin := num("iin")
	if hasPin && hasPout && pin > 0 {
		s["efficiency"] = round1(pout / pin * 100)
	} else {
		s["efficiency"] = nil
	}
	if hasPout && hasIout && iout > 0 {
		s["vout_calc"] = round2(pout / iout)
	} else {
		s["vout_calc"] = nil
	}
	if hasPin && hasVin && vin > 0 {
		s["iin_calc"] = round2(pin / vin)
	} else {
		s["iin_calc"] = nil
	}
	if hasPin && hasVin && hasIin && vin > 0 && iin > 0 {
		s["pf"] = round3(pin / (vin * iin))
	} else {
		s["pf"] = nil
	}
}

// staleFieldList 列出需要前端显式标注的非正常字段:
//  1. 曾成功读到、但本轮缺失或已过期的字段 ("过期");
//  2. 关键状态寄存器首次缺失 (从未读到) —— 这类字段没有时间戳, 若只遍历时间戳就会漏标,
//     导致 ok=false 时 stale_fields 仍为空 (luodaoyi 评审项)。
//
// 两类用 unknown_fields 区分: 命中 unknown_fields 的属"未知(从未读到)", 其余属"过期"。
// 注意: 首次缺失字段仍并入 stale_fields (兼容既有"缺项可见"语义), 前端按 unknown_fields
// 优先显示"未知", 其余显示"过期"。
func staleFieldListWithMissing(snap map[string]any, now time.Time, firstMissing []string) []string {
	fieldFresh.Lock()
	tsCopy := make(map[string]time.Time, len(fieldFresh.ts))
	for k, t := range fieldFresh.ts {
		tsCopy[k] = t
	}
	fieldFresh.Unlock()

	regs, _ := snap["status_regs"].(map[string]any)
	set := make(map[string]bool)
	// 1) 曾读到 (有时间戳) 但本轮缺失或已过期 → 过期
	for k, t := range tsCopy {
		if t.IsZero() {
			continue
		}
		// 状态寄存器新鲜度记在 "status_regs:<寄存器名>" 下, 但其原始字节存在
		// snap["status_regs"][<json key>] 里, 需特殊映射才能判断本轮是否缺失,
		// 否则顶层 snap[k] 恒为不存在 → 新鲜寄存器也会被误报。
		var missing bool
		if strings.HasPrefix(k, "status_regs:") {
			name := strings.TrimPrefix(k, "status_regs:")
			if key, ok := statusRegKeys[name]; ok {
				v, present := regs[key]
				missing = !present || v == nil
			}
		} else {
			v, present := snap[k]
			missing = !present || v == nil
		}
		if missing || now.Sub(t) > FieldStaleAge {
			set[k] = true
		}
	}
	// 2) 关键寄存器首次缺失 (从未读到) → 同样标出, 使缺项可见
	for _, fk := range firstMissing {
		set[fk] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// firstMissingStatusRegs 返回"从未成功读到、且本轮原始字节缺失"的关键寄存器记时 key。
// 仅在快照含 status_regs 时判断 (真实 readAll 总会产生该键; 简化快照不受影响)。
func firstMissingStatusRegs(snap map[string]any) []string {
	regs, hasRegs := snap["status_regs"].(map[string]any)
	if !hasRegs {
		return nil
	}
	fieldFresh.Lock()
	defer fieldFresh.Unlock()
	out := make([]string, 0)
	for _, name := range requiredStatusRegs {
		fk := statusRegFreshKey(name)
		if _, everRead := fieldFresh.ts[fk]; everRead {
			continue // 曾读到 → 属"过期"而非"未知"
		}
		key := statusRegKeys[name]
		if v, present := regs[key]; !present || v == nil {
			out = append(out, fk)
		}
	}
	sort.Strings(out)
	return out
}

// snapshotOK 由合并后的快照判定 ok: 输出电压与状态寄存器都必须是近期真实读到的新鲜值,
// 且输出电压正常、详细状态寄存器无锁存故障。由旧值/计算值补齐或已过期的字段一律不算正常,
// 避免 VOUT 持续读失败时页面长期显示"正常"且不标过期。
func snapshotOK(s map[string]any, now time.Time) bool {
	if s == nil {
		return false
	}
	// STATUS_WORD 本轮必须成功读到: 摘要故障 (summary_other/summary_unknown/summary_mfr)
	// 只在本轮 sw!=nil 时由 decodeStatusRegs 生成, sw==nil 时完全不可知, 不能判正常
	if !fieldIsFresh("status_raw", now) {
		return false
	}
	// 输出电压必须新鲜 (不能用过期旧值或 POUT/IOUT 推算值判定健康)
	if !fieldIsFresh("vout", now) {
		return false
	}
	// 健康判定只认本轮实测的 READ_VOUT (vout_measured); "vout" 在实测失败时会用
	// POUT/IOUT 推算值兜底展示, 若拿它判健康, 实测 0V 后读失败、推算 12V 会把 ok
	// 从 false 翻回 true (asura 评审项)。旧快照/测试无该字段时回退到 vout。
	voutVal := s["vout"]
	if mv, present := s["vout_measured"]; present {
		voutVal = mv
	}
	if v, ok := voutVal.(float64); !ok || v <= 1 || impossibleValue("vout", v) {
		return false
	}
	// 详细状态寄存器必须全部可读: 任一关键寄存器缺失就无法确认无故障, 不能判正常。
	// 不采信其它寄存器的时间 —— 只有 STATUS_VOUT 可读而 STATUS_FANS 缺失时, 同样不能
	// 把空故障列表当作正常。
	for _, name := range requiredStatusRegs {
		if !fieldIsFresh(statusRegFreshKey(name), now) {
			return false
		}
	}
	if regs, ok := s["status_regs"].(map[string]any); ok {
		if f, ok := regs["fault"].([]string); ok && len(f) > 0 {
			// fault 列表已包含 detail 寄存器故障 + decodeStatusRegs 追加的
			// summary_other / summary_mfr (STATUS_WORD 未覆盖的摘要位, PMBus 规范无 detail 寄存器)
			return false
		}
	}
	// POWER_GOOD# 低有效: psok=false 表示输出未就绪, 即使 detail 寄存器无故障也不得判正常
	if regs, ok := s["status_regs"].(map[string]any); ok {
		if psok, ok := regs["psok"].(bool); ok && !psok {
			return false
		}
	}
	return true
}

// StartStatusRefresher 启动状态快照后台刷新循环 (两个入口各调一次)。
// ctx 取消后循环退出，避免 goroutine 泄漏。
// goroutine 用 runtime.LockOSThread 绑定到一个 OS 线程 (M), 独占 CPU 时间片 ——
// 压力测试在同一个进程里起忙循环 goroutine 打满其它 M 线程时, 这个刷新协程仍能稳定拿到
// 调度时间, bitbang 的 100μs time.Sleep 时序不会被调度抖动拖垮。
// 前提: 调用方需保证至少留 1 个 M 给本协程 (stress worker 数应 ≤ NumCPU-1)。
func StartStatusRefresher(bus *Bus, ctx context.Context) {
	go func() {
		runtime.LockOSThread()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			refreshStatusSnapshot(bus)
			if !sleepCtx(ctx, StatusRefreshInterval) {
				return
			}
		}
	}()
}

// statusWithStaleness 复制一份快照并附加 stale 标记 (原快照由刷新协程写, 不能直接改)。
func statusWithStaleness(snap map[string]any, age time.Duration) map[string]any {
	stale := age > StatusSnapshotStaleAge
	out := make(map[string]any, len(snap)+2)
	for k, v := range snap {
		out[k] = v
	}
	out["stale"] = stale
	if stale {
		out["stale_age"] = age.Round(time.Second).String()
	}
	return out
}

// cachedStatus 永远返回状态快照, 不回退实时读。
//
// 为什么不回退 readAll:
//
//	refresh goroutine 持 bus.mu 做 bitbang 时 (正常约 50-150ms, busReset 期间 50ms+50ms),
//	任何 HTTP handler 的 readAll 都会被阻塞在 bus.mu 上, 高负载下可能被拖到数百毫秒甚至
//	超过客户端 fetch timeout → 前端显示 "断链/获取不到"。
//	快照由 refresh goroutine 每 3 秒稳定刷新, 永远不会过期 (最多旧 3 秒, 用户无感)。
//	只有刚启动快照还没刷出来时才安全回退一次 —— 此时 refresh goroutine 也刚开始, 不太
//	可能与 HTTP handler 竞争 bus.mu。
func cachedStatus(bus *Bus) map[string]any {
	statusMu.Lock()
	snap, age := statusSnap, time.Since(statusTs)
	statusMu.Unlock()
	if snap != nil {
		return statusWithStaleness(snap, age)
	}
	// 启动期: 快照未就绪 → 回退实时读, 但每个刷新周期最多一次。
	// 旧实现每次 HTTP 轮询都做一整轮 bitbang: 电源未接时后台刷新永远发布不了快照,
	// 页面每秒轮询都会叠加一次全量读, 持续压总线 (asura 评审项)。
	refreshMu.Lock()
	defer refreshMu.Unlock()
	// 等锁期间后台刷新可能已发布快照, 重新检查, 避免多读一轮。
	statusMu.Lock()
	snap, age = statusSnap, time.Since(statusTs)
	statusMu.Unlock()
	if snap != nil {
		return statusWithStaleness(snap, age)
	}
	bootStatusMu.Lock()
	defer bootStatusMu.Unlock()
	if bootStatusSnap != nil && time.Since(bootStatusTs) < StatusRefreshInterval {
		return statusWithStaleness(bootStatusSnap, time.Since(bootStatusTs))
	}
	// 与后台刷新路径保持一致: ok 用新鲜度感知的 snapshotOK, 并补 stale_fields。
	snap = readAll(bus)
	if snap != nil {
		now := time.Now()
		snap["ok"] = snapshotOK(snap, now)
		missing := firstMissingStatusRegs(snap)
		snap["unknown_fields"] = missing
		snap["stale_fields"] = staleFieldListWithMissing(snap, now, missing)
		snap["stale"] = false
	}
	bootStatusSnap, bootStatusTs = snap, time.Now()
	if snap == nil {
		return nil
	}
	return statusWithStaleness(snap, 0)
}

// ---------------- 参数读取 ----------------

// emptyStatus 生成全空的 /api/status JSON (err 为错误码)。
// stale=false —— 这是实时读结果 (不是快照), stale 判定只在 cachedStatus 里做。
func emptyStatus(err string) map[string]any {
	return attachAlert(map[string]any{
		"ok": false, "error": err, "stale": false,
		"vin": nil, "vout": nil, "iout": nil, "pin": nil, "pout": nil,
		"iin": nil, "iin_calc": nil, "pf": nil,
		"efficiency": nil, "temp1": nil, "temp2": nil, "fan": nil,
		"status_raw": nil, "bus": "gpio", "addr": "0x5b",
		"ts":          time.Now().Unix(),
		"app_version": AppVersion,
		"mfr_id":      "", "mfr_model": "", "mfr_rev": "",
	})
}

// attachAlert 把 SMBALERT# 监测状态并入状态快照 (未启用时 enabled=false)
func attachAlert(m map[string]any) map[string]any {
	mon := alertMon.Load()
	if mon == nil {
		m["alert"] = map[string]any{"enabled": false, "active": false, "count": 0}
	} else {
		m["alert"] = mon.Brief()
	}
	return m
}

// statusWordGarbage 识别总线丢帧读到的垃圾 STATUS_WORD:
//   - 高字节全 1 (0xFF00~0xFFFF): 从机中途掉线, SDA 被上拉电阻拉高的典型表现
//   - 摘要位整组置 1 (0x1F00): MFR/PSOK/FANS/OTHER/UNKNOWN 同时告警, 但没有任何
//     VOUT/IOUT/INPUT 故障 —— 物理上不可能
//
// 真实电源即使出故障, 也不会出现上述组合, 因此可安全判为无效读。
func statusWordGarbage(sw uint16) bool {
	if sw&0xFF00 == 0xFF00 {
		return true
	}
	if sw&0x1F00 == 0x1F00 {
		return true
	}
	return false
}

// impossibleValue 判断遥测值是否为物理上不可能由电源产生的总线垃圾。
// 只拦截物理不可能值; 超出正常范围但物理可能的值 (如 vout=13.5V 过压、temp=90°C、fan=0 停转)
// 必须保留并交由状态字/详细故障寄存器/ok 暴露 —— 真实故障绝不能用旧值掩盖。
func impossibleValue(key string, v float64) bool {
	switch key {
	case "vout": // 12V 输出: 负值或 >20V 物理不可能; 0V/低压不拦 (可能是真实掉电)
		return v < 0 || v > 20
	case "vin": // 交流输入: 负值或 >300V 不可能
		return v < 0 || v > 300
	case "iout", "iin": // 550W/12V≈46A, 负值或 >200A 不可能
		return v < 0 || v > 200
	case "pin", "pout": // 额定 550W, 负值或 >2000W 不可能
		return v < 0 || v > 2000
	case "temp1", "temp2": // 传感器量程外
		return v < -40 || v > 150
	case "fan": // 负转速或 >30000RPM 不可能
		return v < 0 || v > 30000
	}
	return false
}

// valueSanitizer 记录各字段连续读到相同物理不可能值的轮次 (用于持续异常直通)
var valueSanitizer = struct {
	sync.Mutex
	streak map[string]int
	last   map[string]float64
}{streak: make(map[string]int), last: make(map[string]float64)}

// garbageValuePassThrough: 同一字段连续 N 轮读到完全相同的物理不可能值 → 不再吞, 直通暴露。
// 偶发总线垃圾重读即恢复; 持续不变的异常值说明可能是真实硬件/解码异常, 必须让用户看到。
const garbageValuePassThrough = 3

// sanitizeValue 清洗单个遥测值:
//  1. 正常值直接通过, 并清零该字段连续异常计数;
//  2. 物理不可能值先对同寄存器重读一次, 重读正常则用新值 (偶发总线垃圾的典型表现);
//  3. 重读仍异常则计 garbage_value 并置 nil, mergeSnapshot 会用上一轮正常值补齐;
//  4. 同一字段连续 garbageValuePassThrough 轮读到完全相同的异常值 → 直通暴露, 不吞。
func sanitizeValue(key string, v *float64, reread func() *float64) *float64 {
	if v == nil {
		return nil
	}
	if !impossibleValue(key, *v) {
		valueSanitizer.Lock()
		valueSanitizer.streak[key] = 0
		valueSanitizer.Unlock()
		return v
	}
	if v2 := reread(); v2 != nil {
		if !impossibleValue(key, *v2) {
			valueSanitizer.Lock()
			valueSanitizer.streak[key] = 0
			valueSanitizer.Unlock()
			return v2
		}
		v = v2
	}
	NoteGarbageValue()
	valueSanitizer.Lock()
	defer valueSanitizer.Unlock()
	if last, ok := valueSanitizer.last[key]; ok && last == *v {
		valueSanitizer.streak[key]++
	} else {
		valueSanitizer.streak[key] = 1
	}
	valueSanitizer.last[key] = *v
	if valueSanitizer.streak[key] >= garbageValuePassThrough {
		Logf("status: %s 连续 %d 轮读到相同物理不可能值 %.3f, 按持续异常直通暴露", key, valueSanitizer.streak[key], *v)
		return v
	}
	return nil
}

// readAll 实时读一轮电源全部参数并组装 /api/status JSON
func readAll(b *Bus) map[string]any {
	if b == nil {
		return emptyStatus("no-gpio")
	}
	if !b.isConfigured() {
		// 尚未在界面设置 PSCL/PSDA: 不读取电源参数
		return emptyStatus("gpio-not-configured")
	}
	if !b.isOK() {
		return emptyStatus("no-gpio")
	}
	sw, swGap := b.readWordGap(Cmd["STATUS_WORD"])
	// 状态字可信度校验: 总线丢帧时从机会中途掉线、SDA 被上拉拉高, 读到 0xFF00/0xFF0F
	// 这类"高字节全 1"或摘要位整组置 1 的垃圾值。真实电源不可能在输出正常时同时报出
	// 所有故障类别, 所以判为无效并重读一次; 仍无效就丢弃, 不作为故障依据。
	if sw != nil && statusWordGarbage(*sw) {
		NoteGarbageWordGap(swGap) // 用本事务自己的 gap, 不被并发事务串味
		if sw2 := b.readWord(Cmd["STATUS_WORD"]); sw2 != nil && !statusWordGarbage(*sw2) {
			sw = sw2
		} else {
			sw = nil
		}
	}
	var statusRaw any
	if sw != nil {
		statusRaw = fmt.Sprintf("%04X", *sw)
		markFieldFresh("status_raw") // 状态字本轮读到 → 记录新鲜度 (供 stale_fields 标过期)
	}
	vin := sanitizeValue("vin", linear11Ptr(b.readWord(Cmd["READ_VIN"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_VIN"]))
	})
	iin := sanitizeValue("iin", linear11Ptr(b.readWord(Cmd["READ_IIN"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_IIN"]))
	})
	vout := sanitizeValue("vout", readVoutReal(b), func() *float64 { return readVoutReal(b) }) // 用 VOUT_MODE 指数解码
	// 详细状态寄存器: 展示电源状态与告警/故障位 (读失败的寄存器留空)。
	// 按寄存器单独记新鲜度: 只有本轮真实读到的寄存器才标记, 读失败的不沿用其它寄存器
	// 的时间 —— 否则只要任一寄存器可读就把整组当新鲜, snapshotOK 会把空故障列表当正常。
	rawRegs := readStatusRegs(b)
	for _, name := range requiredStatusRegs {
		if v, ok := rawRegs[name]; ok && v != nil {
			markFieldFresh(statusRegFreshKey(name))
		}
	}
	statusRegs := decodeStatusRegs(rawRegs, sw, vout)
	// 一致性校验: STATUS_WORD 的摘要位 (bit15~8) 是芯片根据详细寄存器自动生成的。
	// 状态字全零却读到故障/告警位, 可能是两次独立事务之间新锁存的真实故障, 也可能是
	// 详细寄存器读到丢帧垃圾。必须重读状态字确认: 只有重读后仍为零才丢弃这些位;
	// 重读到非零则保留 (并采用新状态字); 重读失败/垃圾时不静默清除, 保留本轮故障
	// (coderabbit/asura 评审项)。
	if sw != nil && *sw == 0 {
		f, _ := statusRegs["fault"].([]string)
		w, _ := statusRegs["warn"].([]string)
		if len(f) > 0 || len(w) > 0 {
			if sw2 := b.readWord(Cmd["STATUS_WORD"]); sw2 != nil && !statusWordGarbage(*sw2) {
				if *sw2 == 0 {
					statusRegs["fault"] = []string{}
					statusRegs["warn"] = []string{}
				} else {
					sw = sw2
					statusRaw = fmt.Sprintf("%04X", *sw)
					markFieldFresh("status_raw")
					statusRegs = decodeStatusRegs(rawRegs, sw, vout)
				}
			}
		}
	}
	iout := sanitizeValue("iout", linear11Ptr(b.readWord(Cmd["READ_IOUT"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_IOUT"]))
	})
	pin := sanitizeValue("pin", linear11Ptr(b.readWord(Cmd["READ_PIN"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_PIN"]))
	})
	pout := sanitizeValue("pout", linear11Ptr(b.readWord(Cmd["READ_POUT"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_POUT"]))
	})
	t1 := sanitizeValue("temp1", linear11Ptr(b.readWord(Cmd["READ_T1"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_T1"]))
	})
	t2 := sanitizeValue("temp2", linear11Ptr(b.readWord(Cmd["READ_T2"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_T2"]))
	})
	fan := sanitizeValue("fan", linear11Ptr(b.readWord(Cmd["READ_FAN1"])), func() *float64 {
		return linear11Ptr(b.readWord(Cmd["READ_FAN1"]))
	})
	// 按字段记录本轮成功读取的时间戳 (直接读到的非空值才算, 推算值/旧值补齐不算)。
	// 物理不可能值的 pass-through (sanitizeValue 连续 N 轮相同垃圾值后暴露) 也不标新鲜:
	// 否则 snapshotOK fieldIsFresh 会把垃圾值当本轮实测, okFlag 也会判健康, UI 显示
	// "电源工作正常" 同时 vout=25V 这种物理不可能值 (asura 审计)。不标新鲜后 stale_fields
	// 自然把该字段标出, 同时 okFlag/snapshotOK 也加 impossibleValue 防线。
	if vin != nil && !impossibleValue("vin", *vin) {
		markFieldFresh("vin")
	}
	if iin != nil && !impossibleValue("iin", *iin) {
		markFieldFresh("iin")
	}
	if vout != nil && !impossibleValue("vout", *vout) {
		markFieldFresh("vout")
	}
	if iout != nil && !impossibleValue("iout", *iout) {
		markFieldFresh("iout")
	}
	if pin != nil && !impossibleValue("pin", *pin) {
		markFieldFresh("pin")
	}
	if pout != nil && !impossibleValue("pout", *pout) {
		markFieldFresh("pout")
	}
	if t1 != nil && !impossibleValue("temp1", *t1) {
		markFieldFresh("temp1")
	}
	if t2 != nil && !impossibleValue("temp2", *t2) {
		markFieldFresh("temp2")
	}
	if fan != nil && !impossibleValue("fan", *fan) {
		markFieldFresh("fan")
	}
	// 风扇当前占空比 (FAN_COMMAND_1 读回): 自动模式下由固件写入目标值, 供界面展示只读滑杆
	var fanDuty any
	if d := b.fanDutyPct(); d != nil {
		fanDuty = *d
	}

	var eff any
	if pin != nil && pout != nil && *pin > 0 {
		eff = round1(*pout / *pin * 100)
	}
	var calcVout any
	if pout != nil && iout != nil && *iout > 0 {
		calcVout = round2(*pout / *iout)
	}
	var iinCalc any
	if pin != nil && vin != nil && *vin > 0 {
		iinCalc = round2(*pin / *vin)
	}
	// 功率因数: PF = 有功功率 PIN / (VIN × IIN)。交流输入下 PF<1(含无功/谐波分量)
	var pf any
	if pin != nil && vin != nil && iin != nil && *vin > 0 && *iin > 0 {
		pf = round3(*pin / (*vin * *iin))
	}

	if energyStats != nil && pin != nil && *pin >= 0 {
		energyStats.UpdatePin(*pin) // 刷新实时功率显示 (积分由后台采样器负责)
	}

	mfrID, mfrModel := getMfr(b)
	var voutFinal any = fval(vout)
	if voutFinal == nil {
		voutFinal = calcVout
	}
	// ok 语义 = "本轮通信完整成功且输出正常"。
	// 必须同时满足:
	//   1) STATUS_WORD 本轮成功读到且非垃圾 (否则摘要故障不可知, 不能判正常)
	//   2) 输出电压实测值 > 1V (非推算值兜底)
	//   3) 详细状态寄存器 + 摘要位均无故障 (status_regs.fault)
	//   4) POWER_GOOD# 未被拉低 (psok=true; pgood_low 已追加到 warn)
	// 注: 上一轮 sw==nil 时 decodeStatusRegs 会把 psok 设为 false, 所以即使 statusWordOk
	//     这项没加, okFlag 也会因 psok=false 而判 false —— 但显式加上更清晰 (asura 五审)。
	statusWordOk := sw != nil && !statusWordGarbage(*sw)
	faults, _ := statusRegs["fault"].([]string)
	psok := true
	if p, ok := statusRegs["psok"].(bool); ok {
		psok = p
	}
	// vout 必须真实可读且物理可能: sanitizeValue 的 pass-through 会返回不可能值本身 (连续 N 轮相同垃圾值暴露),
	// 但它永远不能当作健康值 —— 物理不可能说明总线/解码链路有问题, ok 必须判 false (asura 审计)。
	okFlag := statusWordOk && vout != nil && *vout > 1 && !impossibleValue("vout", *vout) && len(faults) == 0 && psok
	return attachAlert(map[string]any{
		"ok": okFlag, "status_raw": statusRaw, "status_regs": statusRegs,
		"vin": fval(vin), "vout": voutFinal, "vout_calc": calcVout,
		// vout_measured 只放本轮实测 READ_VOUT (nil=读失败), 供 snapshotOK 判健康;
		// vout 允许用推算值兜底展示, 二者不能混用 (asura 评审项)。
		"vout_measured": fval(vout),
		"iout":          fval(iout), "iin": fval(iin), "iin_calc": iinCalc,
		"pin": fval(pin), "pout": fval(pout),
		"efficiency": eff, "pf": pf,
		"temp1": fval(t1), "temp2": fval(t2), "fan": fval(fan), "fan_duty": fanDuty,
		"mfr_id": mfrID, "mfr_model": mfrModel,
		"fan_mode":    b.fanModeNow(),
		"bus":         "gpio",
		"addr":        fmt.Sprintf("0x%02X", b.addr),
		"ts":          time.Now().Unix(),
		"app_version": AppVersion,
		"bitbang":     BitbangStats(),
	})
}

// ---------------- HTTP 服务 ----------------

// AdminCheck 写操作管理员鉴权钩子, 与宿主应用同一套校验 (宿主挂载前注入其 isAdmin,
// 校验 X-Trim-Isadmin 头)。未注入时 (独立运行) 默认放行, 保持旧行为。
var AdminCheck = func(r *http.Request) bool { return true }

// jsonBodyMaxBytes POST JSON body 上限 (对齐宿主配置接口的 LimitReader 做法)
const jsonBodyMaxBytes = 1 << 20

type AppServer struct {
	Bus        *Bus
	WebRoot    string
	ConfigPath string
	// DetectFn 可注入的自动探测函数 (单测失败路径用, 绕过真实 bitbang 扫描);
	// nil 时使用 Bus.autoDetect。第三个返回值是探测收尾清理错误 (针脚释放失败)。
	DetectFn func(ctx context.Context) (string, string, error)
	// LifecycleCtx 宿主服务生命周期 ctx (启动时注入): 延迟后台任务 (切回自动的
	// RPM 诊断读回等) 必须用它而非请求 ctx —— 请求一返回 ctx 即取消, 延迟任务
	// 永远发不出; 合并的后续请求也不能被第一个请求的结束所取消。
	LifecycleCtx context.Context
}

var mimeTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "application/javascript; charset=utf-8",
	".png":  "image/png",
	".svg":  "image/svg+xml",
}

// stripGateway 剥掉网关前缀 (独立 serve 经网关反代时路径还原)
func (s *AppServer) stripGateway(path string) string {
	if strings.HasPrefix(path, GatewayPrefix) {
		path = path[len(GatewayPrefix):]
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}
	if path == "" {
		return "/"
	}
	return path
}

// send 统一写响应: 字符串/字节直出, 其他按 JSON 编码
func (s *AppServer) send(w http.ResponseWriter, code int, body any, ctype string) {
	var data []byte
	switch v := body.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	default:
		data, _ = json.Marshal(body)
		if ctype == "" {
			ctype = "application/json"
		}
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	w.Write(data)
}

// serveStatic 提供 WebRoot 内静态文件 (防目录穿越)
func (s *AppServer) serveStatic(w http.ResponseWriter, path string) {
	if path == "/" || path == "" {
		path = "/index.html"
	}
	root, _ := filepath.Abs(s.WebRoot)
	full, err := filepath.Abs(filepath.Join(s.WebRoot, strings.TrimPrefix(path, "/")))
	if err != nil || !strings.HasPrefix(full, root+string(filepath.Separator)) {
		s.send(w, 404, "Not Found", "text/plain; charset=utf-8")
		return
	}
	if info, err := os.Stat(full); err != nil || info.IsDir() {
		s.send(w, 404, "Not Found", "text/plain; charset=utf-8")
		return
	}
	data, err := os.ReadFile(full)
	if err != nil {
		s.send(w, 404, "Not Found", "text/plain; charset=utf-8")
		return
	}
	ctype := mimeTypes[strings.ToLower(filepath.Ext(full))]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	s.send(w, 200, data, ctype)
}

// saveConfig 把当前针脚配置 (PSCL/PSDA/告警) 写入 crps.json。
// alert_pin 为空 (未启用) 时省略该字段, 与"缺省即未启用"的读取约定一致。
func (s *AppServer) saveConfig() error {
	scl, sda := s.Bus.pinNames()
	cfg := map[string]string{"scl_pin": scl, "sda_pin": sda}
	if a := s.Bus.alertPinName(); a != "" {
		cfg["alert_pin"] = a
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.ConfigPath, data, 0644)
}

// doGet 分发 GET 请求到各 API 端点 (非 /api/ 路径回落静态文件)
func (s *AppServer) doGet(w http.ResponseWriter, r *http.Request, p string) {
	ctx := r.Context()
	switch p {
	case "/api/status":
		s.send(w, 200, cachedStatus(s.Bus), "application/json")
	case "/api/bus":
		addr := "0x5b"
		if s.Bus != nil {
			addr = fmt.Sprintf("0x%02X", s.Bus.addr)
		}
		s.send(w, 200, map[string]any{"bus": "gpio", "addr": addr}, "application/json")
	case "/api/energy":
		if energyStats != nil {
			s.send(w, 200, energyStats.Snapshot(), "application/json")
		} else {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-energy"}, "application/json")
		}
	case "/api/alerts":
		// SMBALERT# 告警历史 (只读; 清零走 POST /api/alerts)
		mon := alertMon.Load()
		if mon == nil {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-alert"}, "application/json")
			return
		}
		s.send(w, 200, mon.Snapshot(), "application/json")
	case "/api/log":
		// 下载运行日志 (可能含硬件信息, 与写操作同级要求管理员)。
		// O_NOFOLLOW 拒绝符号链接 (/tmp 多用户可写, 防 root 被劫持读任意文件);
		// 完整错误只记服务端日志, 不向客户端回显原始错误文本 (防泄露服务器路径)。
		if !AdminCheck(r) {
			s.send(w, http.StatusForbidden, map[string]any{"error": "仅管理员可以下载日志"}, "application/json")
			return
		}
		f, err := os.OpenFile(LogPath, os.O_RDONLY|openNoFollow, 0)
		if err != nil {
			s.send(w, 200, "日志文件不存在(尚无输出)", "text/plain; charset=utf-8")
			return
		}
		defer f.Close()
		if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
			s.send(w, 200, "日志文件不存在(尚无输出)", "text/plain; charset=utf-8")
			return
		}
		body, err := io.ReadAll(f)
		if err != nil {
			Logf("读取运行日志失败: %v", err)
			s.send(w, 500, map[string]any{"error": "read-failed"}, "application/json")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="psu-monitor.log"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(200)
		w.Write(body)
	case "/api/config":
		if s.Bus != nil {
			scl, sda := s.Bus.pinNames()
			// readable 带 TTL 缓存, 前端轮询 config 不会持续压总线
			s.send(w, 200, map[string]any{
				"ok":          true,
				"scl_pin":     scl,
				"sda_pin":     sda,
				"alert_pin":   s.Bus.alertPinName(),
				"pins":        UIPins,
				"connected":   s.Bus.isOK(),        // 仅 GPIO 方向是否 OK
				"readable":    s.Bus.readable(ctx), // 真实能否读到电源数据 (TTL 缓存)
				"configured":  s.Bus.isConfigured(),
				"app_version": AppVersion,
			}, "application/json")
		} else {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-gpio"}, "application/json")
		}
	default:
		if strings.HasPrefix(p, "/api/") {
			s.send(w, 404, map[string]any{"error": "not found"}, "application/json")
		} else {
			s.serveStatic(w, p)
		}
	}
}

// readJSONBody 读并解析 POST JSON body: 超过 jsonBodyMaxBytes 返回 *http.MaxBytesError,
// 非法 JSON 返回解析错误。调用方必须拒绝出错请求, 不得以默认值继续执行写操作
// (静默截断可能把超限/残缺 body 解析成"合法"默认值而误写硬件)。
func readJSONBody(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, jsonBodyMaxBytes))
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m == nil { // JSON "null": Unmarshal 不报错但置 nil, 按非法 body 拒绝 (否则调用方空响应 200)
		return nil, errors.New("body 必须是 JSON 对象")
	}
	return m, nil
}

// jsonBodyOrReject 读取并校验 POST JSON body; 非法 JSON 回 400 / 超限回 413 并返回 nil
// (调用方须立即 return 停止处理)
func (s *AppServer) jsonBodyOrReject(w http.ResponseWriter, r *http.Request) map[string]any {
	m, err := readJSONBody(w, r)
	if err == nil {
		return m
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		s.send(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "请求体超过 1MB 上限"}, "application/json")
	} else {
		s.send(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "非法 JSON 请求体"}, "application/json")
	}
	return nil
}

// doPost 分发 POST 请求 (所有写接口先过管理员鉴权)
func (s *AppServer) doPost(w http.ResponseWriter, r *http.Request, p string) {
	ctx := r.Context()
	// 所有写接口 (fan/config/detect/energy reset) 要求管理员, 与宿主同一套鉴权
	if !AdminCheck(r) {
		s.send(w, http.StatusForbidden, map[string]any{"error": "仅管理员可以执行此操作"}, "application/json")
		return
	}
	switch p {
	case "/api/fan":
		if s.Bus == nil || !s.Bus.isConfigured() {
			s.send(w, 200, map[string]any{"ok": false, "error": "gpio-not-configured"}, "application/json")
			return
		}
		if !s.Bus.isOK() {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-gpio"}, "application/json")
			return
		}
		body := s.jsonBodyOrReject(w, r)
		if body == nil {
			return // 非法/超限 body 已回 400/413
		}
		mode := "manual"
		if m, ok := body["mode"].(string); ok {
			mode = m
		}
		pct := 10
		if v, ok := body["pct"].(float64); ok {
			pct = int(v)
		} else if v, ok := body["percent"].(float64); ok {
			pct = int(v)
		}
		if pct < 10 { // 手动指定占比范围 10-100%
			pct = 10
		}
		if pct > 100 {
			pct = 100
		}
		// 延迟诊断用服务生命周期 ctx (nil 时回退请求 ctx: 独立嵌入场景未注入)。
		diagCtx := s.LifecycleCtx
		if diagCtx == nil {
			diagCtx = ctx
		}
		ok := s.Bus.setFan(diagCtx, mode, pct)
		// 异步延后刷新快照: 不在响应路径同步读 (会与后台循环/连续切换抢总线锁拖慢响应),
		// 等 ~1.2s 让电源固件转速先动起来再读一轮, 前端随后立即拉取, 转速显示延迟
		// 从最坏 ~6s (快照3s+轮询3s) 压到 ~1.5s。合并标记防连点堆积多个刷新。
		if ok && fanSnapRefresh.CompareAndSwap(false, true) {
			go func() {
				time.Sleep(1200 * time.Millisecond)
				refreshStatusSnapshot(s.Bus)
				fanSnapRefresh.Store(false)
			}()
		}
		s.send(w, 200, map[string]any{"ok": ok, "mode": s.Bus.fanModeNow(), "pct": pct}, "application/json")
	case "/api/config":
		configMu.Lock()
		defer configMu.Unlock()
		if s.Bus == nil {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-gpio"}, "application/json")
			return
		}
		body := s.jsonBodyOrReject(w, r)
		if body == nil {
			return // 非法/超限 body 已回 400/413
		}
		var sclPtr, sdaPtr *string
		if v, ok := body["scl_pin"].(string); ok {
			sclPtr = &v
		}
		if v, ok := body["sda_pin"].(string); ok {
			sdaPtr = &v
		}
		var alertPtr *string // 允许显式传空串停用; 字段缺省时保持原设置
		if v, ok := body["alert_pin"].(string); ok {
			alertPtr = &v
		}
		// 先按"请求的最终 SCL/SDA/告警"三针脚组合校验冲突, 再协调释放旧告警针脚并切换。
		// 否则 SCL 改用旧告警针脚 + 同时停用告警 这类最终无冲突的请求, 会被旧告警针脚
		// 提前拒绝, 或在校验失败前就改动了一半配置 (coderabbit 评审项)。
		curScl, curSda := s.Bus.pinNames()
		ns, nd := curScl, curSda
		if sclPtr != nil {
			ns = *sclPtr
		}
		if sdaPtr != nil {
			nd = *sdaPtr
		}
		na := s.Bus.alertPinName()
		if alertPtr != nil {
			na = *alertPtr
		}
		badPin := func(name string) bool { _, ok := GPPins[name]; return !ok }
		switch {
		case badPin(ns) || badPin(nd):
			s.send(w, 200, map[string]any{"ok": false, "msg": "未知引脚: " + ns + " / " + nd}, "application/json")
			return
		case ns == nd:
			s.send(w, 200, map[string]any{"ok": false, "msg": "SCL 与 SDA 不能是同一根针"}, "application/json")
			return
		case na != "" && badPin(na):
			s.send(w, 200, map[string]any{"ok": false, "msg": "未知引脚: " + na}, "application/json")
			return
		case na != "" && (na == ns || na == nd):
			s.send(w, 200, map[string]any{"ok": false, "msg": "告警针脚不能与 PSCL/PSDA 相同"}, "application/json")
			return
		}
		// 最终组合无冲突: 若告警针脚要变, 先解除旧告警针脚占用 (旧针脚本就是输入,
		// 只清逻辑占用), 让新 SCL/SDA 可以使用它; 切换失败时回滚告警针脚。
		prevAlert := s.Bus.alertPinName()
		alertChanged := alertPtr != nil && *alertPtr != prevAlert
		setAlert := func(name string) (bool, string) {
			if m := alertMon.Load(); m != nil {
				return m.SetPin(name)
			}
			return s.Bus.SetAlertPin(name)
		}
		if alertChanged && prevAlert != "" {
			if aok, amsg := setAlert(""); !aok {
				s.send(w, 200, map[string]any{"ok": false, "msg": "无法释放旧告警针脚: " + amsg}, "application/json")
				return
			}
		}
		ok, msg := s.Bus.reconfigure(sclPtr, sdaPtr)
		if !ok {
			// reconfigure 失败: 先把 bus 针脚恢复, 再恢复 alert pin (asura 二审:
			// 此时 prevAlert 可能已被 reconfigure 分配给 SCL/SDA, 直接 setAlert(prevAlert)
			// 会因 pin == scl/sda 校验拒绝)
			s.Bus.reconfigure(&curScl, &curSda)
			if alertChanged && prevAlert != "" {
				if aok, amsg := setAlert(prevAlert); !aok {
					Logf("GPIO 回滚: 恢复告警针脚 %s 失败: %v (bus 已恢复 %s/%s)", prevAlert, amsg, curScl, curSda)
				}
			}
			scl, sda := s.Bus.pinNames()
			s.send(w, 200, map[string]any{
				"ok": false, "msg": msg,
				"scl_pin": scl, "sda_pin": sda, "alert_pin": s.Bus.alertPinName(),
			}, "application/json")
			return
		}
		if alertChanged {
			// 告警针脚与 SCL/SDA 冲突或方向写失败必须如实报失败, 不得静默忽略
			if aok, amsg := setAlert(*alertPtr); !aok {
				// 新告警针脚设置失败: 整体回滚到原配置 (asura 三审: prevAlert 已在
				// 前面释放, 不恢复会丢告警监控, 运行态与 crps.json 不一致)。回滚顺序
				// 与 reconfigure 失败分支一致: 先恢复 bus 针脚, 再恢复旧告警针脚
				// (prevAlert 可能已被新 reconfigure 分配给 SCL/SDA, 回滚后冲突解除)。
				s.Bus.reconfigure(&curScl, &curSda)
				if prevAlert != "" {
					if rok, rmsg := setAlert(prevAlert); !rok {
						Logf("GPIO 回滚: 恢复告警针脚 %s 失败: %v (bus 已恢复 %s/%s)", prevAlert, rmsg, curScl, curSda)
					}
				}
				scl, sda := s.Bus.pinNames()
				s.send(w, 200, map[string]any{
					"ok": false, "msg": "告警针脚设置失败, 已回滚原配置: " + amsg,
					"scl_pin": scl, "sda_pin": sda, "alert_pin": s.Bus.alertPinName(),
				}, "application/json")
				return
			}
		}
		if ok && s.ConfigPath != "" {
			if err := s.saveConfig(); err != nil {
				Logf("GPIO 配置写盘失败 (%s): %v", s.ConfigPath, err) // 完整错误只记服务端, 不回显路径
				msg = "已应用, 但配置保存失败"
			}
		}
		scl, sda := s.Bus.pinNames()
		s.send(w, 200, map[string]any{
			"ok": ok, "msg": msg,
			"scl_pin": scl, "sda_pin": sda, "alert_pin": s.Bus.alertPinName(),
		}, "application/json")
	case "/api/detect":
		configMu.Lock()
		defer configMu.Unlock()
		if s.Bus == nil {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-gpio"}, "application/json")
			return
		}
		detect := s.Bus.autoDetect
		if s.DetectFn != nil {
			detect = s.DetectFn // 单测注入, 绕过真实 bitbang 扫描
		}
		scl, sda, cleanupErr := detect(ctx)
		if scl == "" {
			if cleanupErr != nil {
				// 未找到接线且收尾清理失败: 针脚可能仍为输出, 必须与
				// "未找到且已清理完成" 区分开。错误细节只记服务端日志,
				// 不下发给调用方 (内部针脚/寄存器信息无须暴露)。
				Logf("探测未命中且清理失败: %v", cleanupErr)
				s.send(w, 200, map[string]any{
					"ok": false, "found": false, "cleanup_failed": true,
					"msg": "探测未命中, 且清理 GPIO 失败, 请重试",
				}, "application/json")
				return
			}
			s.send(w, 200, map[string]any{
				"ok": false, "found": false,
				"msg": "未探测到电源接线, 请检查线缆后重试",
			}, "application/json")
			return
		}
		// 找到接线 ≠ 已应用: reconfigure (方向写+总线复位) 失败必须如实上报,
		// 不得无条件回 ok:true 让界面误以为已就绪
		ok, msg := s.Bus.reconfigure(&scl, &sda)
		if !ok {
			Logf("探测到接线 PSCL=%s PSDA=%s 但应用失败: %s", scl, sda, msg)
			s.send(w, 200, map[string]any{
				"ok": false, "found": true, "applied": false, "saved": false,
				"scl_pin": scl, "sda_pin": sda,
				"error": "apply-failed",
				"msg":   "已找到接线 PSCL=" + scl + " PSDA=" + sda + "，但应用失败: " + msg,
			}, "application/json")
			return
		}
		// 已应用 ≠ 已保存: 写盘失败要明确返回给界面 (重启后配置会丢), 不能只记日志
		saved := true
		resultMsg := "自动探测到接线 PSCL=" + scl + " PSDA=" + sda + "，已应用并保存"
		if s.ConfigPath != "" {
			if err := s.saveConfig(); err != nil {
				Logf("已探测到, 但配置保存失败 (%s): %v", s.ConfigPath, err) // 完整错误只记服务端
				saved = false
				resultMsg = "已应用 PSCL=" + scl + " PSDA=" + sda + "，但配置保存失败，重启后会丢失"
			}
		}
		s.send(w, 200, map[string]any{
			"ok": true, "found": true, "applied": true, "saved": saved,
			"scl_pin": scl, "sda_pin": sda, "msg": resultMsg,
		}, "application/json")
	case "/api/alerts":
		mon := alertMon.Load()
		if mon == nil {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-alert"}, "application/json")
			return
		}
		body := s.jsonBodyOrReject(w, r)
		if body == nil {
			return // 非法/超限 body 已回 400/413
		}
		if action, _ := body["action"].(string); action == "reset" {
			if err := mon.Reset(); err != nil { // 内存已清但落盘失败: 如实报错, 避免重启后旧记录复活
				s.send(w, 500, map[string]any{"ok": false, "error": "alerts-save-failed"}, "application/json")
				return
			}
			s.send(w, 200, map[string]any{"ok": true, "msg": "告警记录已清零"}, "application/json")
		} else {
			s.send(w, 200, map[string]any{"ok": false, "error": "unknown-action"}, "application/json")
		}
	case "/api/energy":
		if energyStats == nil {
			s.send(w, 200, map[string]any{"ok": false, "error": "no-energy"}, "application/json")
			return
		}
		body := s.jsonBodyOrReject(w, r)
		if body == nil {
			return // 非法/超限 body 已回 400/413
		}
		action, _ := body["action"].(string)
		if action == "reset" {
			if err := energyStats.Reset(); err != nil { // 内存已清但落盘失败: 如实报错, 避免重启后旧统计复活
				s.send(w, 500, map[string]any{"ok": false, "error": "energy-save-failed"}, "application/json")
				return
			}
			s.send(w, 200, map[string]any{"ok": true, "msg": "耗电统计已清零"}, "application/json")
		} else {
			s.send(w, 200, map[string]any{"ok": false, "error": "unknown-action"}, "application/json")
		}
	default:
		s.send(w, 404, map[string]any{"error": "not found"}, "application/json")
	}
}

// ServeHTTP 实现 http.Handler: 剥网关前缀后按方法分发
func (s *AppServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := s.stripGateway(r.URL.Path)
	switch r.Method {
	case http.MethodGet:
		s.doGet(w, r, p)
	case http.MethodPost:
		s.doPost(w, r, p)
	default:
		s.send(w, 405, map[string]any{"error": "method not allowed"}, "application/json")
	}
}

// APIHandler 供宿主应用 (tad-module) 挂载 CRPS API 子路由:
// 宿主以 mux.Handle("/api/crps/", srv.APIHandler()) 挂载, 本 handler 把
// 融合挂载路径 /api/crps/<ep> 改写回板块原路由 /api/<ep> 后分发,
// 与独立 serve 模式行为一致。
// 融合模式下静态 UI 由宿主的 WebRoot FileServer 提供, 不经过本 handler。
func (s *AppServer) APIHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := r.URL.Path; strings.HasPrefix(p, "/api/crps/") {
			r.URL.Path = "/api/" + strings.TrimPrefix(p, "/api/crps/")
		}
		s.ServeHTTP(w, r)
	})
}

// ---------------- 启动自检 ----------------

// LogStartup 启动自检 (原 serve 入口启动段): GPIO 已配置时读一次 VIN 判断接线连通,
// 否则提示先在界面设置。sclPin/sdaPin 为配置文件解析出的原始引脚名 (NewBus 可能已回退纠正)。
func LogStartup(bus *Bus, sclPin, sdaPin string) {
	if bus.isConfigured() {
		var vin *uint16
		if bus.isOK() {
			vin = bus.readWord(Cmd["READ_VIN"])
		}
		scl, sda := bus.pinNames()
		Logf("GPIO bitbang PMBus: SCL=%s(0x%X/b%d) SDA=%s(0x%X/b%d) addr=0x%02X readable=%s",
			scl, GPPins[scl].Port, GPPins[scl].Bit,
			sda, GPPins[sda].Port, GPPins[sda].Bit, bus.addr,
			map[bool]string{true: "YES", false: "NO"}[vin != nil])
	} else {
		Logf("GPIO 引脚未配置: 请在界面设置 PSCL/PSDA 后开始读取。默认候选 SCL=%s SDA=%s", sclPin, sdaPin)
	}
}
