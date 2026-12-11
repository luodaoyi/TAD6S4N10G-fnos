package crpsump

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// setFieldFreshAt 直接把某字段的最后成功时间设为指定时刻 (测试用, 便于模拟"已过期")。
func setFieldFreshAt(key string, at time.Time) {
	fieldFresh.Lock()
	fieldFresh.ts[key] = at
	fieldFresh.Unlock()
}

// markAllStatusRegsFresh 把全部关键状态寄存器的最后成功时间设为指定时刻 (测试用)。
func markAllStatusRegsFresh(at time.Time) {
	for _, name := range requiredStatusRegs {
		setFieldFreshAt(statusRegFreshKey(name), at)
	}
}

// containsStr 判断字符串切片是否含某元素。
func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// resetSnapshotState 重置快照相关全局状态并在测试结束后恢复各类替身, 避免跨用例污染。
func resetSnapshotState(t *testing.T) {
	t.Helper()
	statusMu.Lock()
	statusSnap = nil
	statusTs = time.Time{}
	statusMu.Unlock()
	bootStatusMu.Lock()
	bootStatusSnap, bootStatusTs = nil, time.Time{}
	bootStatusMu.Unlock()
	statusFailCount.Store(0)
	resetFieldFresh()
	setReadWordOverride(nil)
	setReadByteOverride(nil)
	setBusResetHook(nil)
	prewarmMfrCache()
	t.Cleanup(func() {
		setReadWordOverride(nil)
		setReadByteOverride(nil)
		setBusResetHook(nil)
	})
}

// prewarmMfrCache 预置厂商信息负缓存, 让 readAll 跳过 readMfr 的 3×200ms 重试, 保持测试快。
func prewarmMfrCache() {
	mfrMu.Lock()
	mfrFailTs = time.Now().Unix()
	mfrMu.Unlock()
}

// newConfiguredTestBus 构造一个已配置、GPIO 可用的测试总线 (不做真实端口写)。
func newConfiguredTestBus(t *testing.T) *Bus {
	t.Helper()
	b := NewBus("19", "22", false)
	b.pio = &mockPIO{}
	b.setConfigured(true)
	b.mu.Lock()
	b.ok = true
	b.mu.Unlock()
	stubPortAvailable(t, true)
	return b
}

// ---------------- 纯函数设备无关测试 (不触碰 Bus/GPIO) ----------------

// 单字段连续失败超过阈值: mergeSnapshot 不再携带过期旧值 (显式置空)。
func TestMergeSnapshotDropsExpiredCarry(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	prev := map[string]any{"vout": 12.0}

	// vout 已过期 → 不得携带
	setFieldFreshAt("vout", now.Add(-(FieldStaleAge + time.Second)))
	cur := map[string]any{"vout": nil}
	out := mergeSnapshot(prev, cur, now)
	if out["vout"] != nil {
		t.Fatalf("过期 vout 不应被旧值携带, got %v", out["vout"])
	}

	// vout 仍在有效期内 → 应携带 (避免偶发丢帧让前端看到 null)
	setFieldFreshAt("vout", now.Add(-5*time.Second))
	cur2 := map[string]any{"vout": nil}
	out2 := mergeSnapshot(prev, cur2, now)
	if v, _ := out2["vout"].(float64); v != 12.0 {
		t.Fatalf("有效期内的 vout 应被携带, got %v", out2["vout"])
	}
}

// 健康判断不采信过期 vout: 旧 VOUT 即使值正常也不能判 ok。
func TestSnapshotOKRejectsStaleVout(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	snap := map[string]any{
		"vout":        12.0,
		"status_regs": map[string]any{"fault": []string{}},
	}

	setFieldFreshAt("vout", now.Add(-5*time.Second))
	setFieldFreshAt("status_raw", now.Add(-5*time.Second))
	markAllStatusRegsFresh(now.Add(-5 * time.Second))
	if !snapshotOK(snap, now) {
		t.Fatal("新鲜 vout + 无故障 应判 ok")
	}

	// vout 过期 → 即便值还在 (由旧值补齐), 也不得判正常
	setFieldFreshAt("vout", now.Add(-(FieldStaleAge + time.Second)))
	if snapshotOK(snap, now) {
		t.Fatal("过期 vout 不应判 ok")
	}
}

// 告警寄存器不可读: vout 正常但状态寄存器读不到 → 无法确认无故障, 不得判 ok。
func TestSnapshotOKRejectsUnreadableStatusRegs(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	snap := map[string]any{
		"vout":        12.0,
		"status_regs": map[string]any{"fault": []string{}},
	}
	setFieldFreshAt("vout", now)
	setFieldFreshAt("status_raw", now)

	// 不标记 status_regs 新鲜 → 视为不可读
	if snapshotOK(snap, now) {
		t.Fatal("状态寄存器不可读时不应判 ok")
	}

	// 寄存器可读且无故障 → ok
	markAllStatusRegsFresh(now)
	if !snapshotOK(snap, now) {
		t.Fatal("状态寄存器可读且无故障应判 ok")
	}

	// 有锁存故障 → 不 ok
	snap["status_regs"] = map[string]any{"fault": []string{"VOUT_OV_FAULT"}}
	if snapshotOK(snap, now) {
		t.Fatal("存在故障位时不应判 ok")
	}
}

// 读数恢复: 字段过期判不 ok 后, 下一轮成功读到 → 重新判 ok。
func TestSnapshotOKRecoversAfterFreshRead(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	snap := map[string]any{
		"vout":        12.0,
		"status_regs": map[string]any{"fault": []string{}},
	}
	setFieldFreshAt("vout", now.Add(-(FieldStaleAge + time.Second)))
	setFieldFreshAt("status_raw", now.Add(-(FieldStaleAge + time.Second)))
	markAllStatusRegsFresh(now)
	if snapshotOK(snap, now) {
		t.Fatal("vout 过期时不应判 ok")
	}

	// 模拟本轮重新读到 vout: 刷新其最后成功时间
	setFieldFreshAt("vout", now)
	setFieldFreshAt("status_raw", now)
	if !snapshotOK(snap, now) {
		t.Fatal("vout 恢复读取后应重新判 ok")
	}
}

// staleFieldList 显式标出"曾读到但本轮缺失/已过期"的字段。
func TestStaleFieldListReportsMissingAndExpired(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	setFieldFreshAt("vout", now.Add(-(FieldStaleAge + time.Second))) // 过期
	setFieldFreshAt("vin", now)                                      // 新鲜且本轮有值
	snap := map[string]any{"vin": 230.0}                             // vout 缺失

	list := staleFieldListWithMissing(snap, now, firstMissingStatusRegs(snap))
	if !containsStr(list, "vout") {
		t.Fatalf("应报告过期缺失的 vout, got %v", list)
	}
	if containsStr(list, "vin") {
		t.Fatalf("新鲜且有值的 vin 不应报告, got %v", list)
	}
}

// ---------------- 集成测试 (经 readAll/refreshStatusSnapshot, 用 override 注入采样) ----------------

func u16p(v uint16) *uint16 { return &v }
func u8p(v uint8) *uint8    { return &v }

// goodReadWord 模拟一轮可读的正常采样: 状态字 0、VIN 230V、VOUT 12V、IOUT 0A。
func goodReadWord(b *Bus, cmd byte) *uint16 {
	switch cmd {
	case Cmd["STATUS_WORD"]:
		return u16p(0x0000)
	case Cmd["READ_VIN"]:
		return u16p(0xF9CC) // linear11: 230V
	case Cmd["VOUT_MODE"]:
		return u16p(0x0017) // exp=-9
	case Cmd["READ_VOUT"]:
		return u16p(0x1800) // 6144 * 2^-9 = 12.0V
	case Cmd["READ_IOUT"]:
		return u16p(0x0000)
	default:
		return nil
	}
}

// zeroReadByte 模拟状态寄存器全部读到 0 (无故障)。
func zeroReadByte(b *Bus, cmd byte) *uint8 { return u8p(0) }

// nilReadByte 模拟状态寄存器全部读失败。
func nilReadByte(b *Bus, cmd byte) *uint8 { return nil }

// dropFansReadByte 模拟仅 STATUS_FANS 读失败, 其它状态寄存器正常读到 0 (无故障)。
func dropFansReadByte(b *Bus, cmd byte) *uint8 {
	if cmd == Cmd["STATUS_FANS"] {
		return nil
	}
	return u8p(0)
}

// 正常一轮: vout 与状态寄存器均新鲜 → ok=true, 无过期字段。
func TestRefreshSnapshotNormalOK(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	setReadWordOverride(goodReadWord)
	setReadByteOverride(zeroReadByte)

	refreshStatusSnapshot(b)
	out := cachedStatus(b)
	if ok, _ := out["ok"].(bool); !ok {
		t.Fatalf("正常采样应判 ok=true, got ok=%v vout=%v", out["ok"], out["vout"])
	}
	if sf, _ := out["stale_fields"].([]string); len(sf) != 0 {
		t.Fatalf("正常采样不应有过期字段, got %v", sf)
	}
}

// 告警寄存器不可读 (端到端): vout 正常但状态寄存器读不到 → ok=false。
func TestRefreshSnapshotStatusRegsUnreadableNotOK(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	setReadWordOverride(goodReadWord)
	setReadByteOverride(nilReadByte) // 状态寄存器全部失败

	refreshStatusSnapshot(b)
	out := cachedStatus(b)
	if ok, _ := out["ok"].(bool); ok {
		t.Fatalf("状态寄存器不可读时应判 ok=false, vout=%v status_raw=%v", out["vout"], out["status_raw"])
	}
	// 总线仍有响应 (vout 读到), 不应触发自动复位
	if c := statusFailCount.Load(); c != 0 {
		t.Fatalf("部分字段可读不应累计失败计数, got %d", c)
	}
}

// 单字段 (VOUT) 持续失败超阈值: 端到端验证 ok 变 false 且字段被显式标过期。
func TestRefreshSnapshotVoutExpiredNotOK(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	setReadWordOverride(goodReadWord)
	setReadByteOverride(zeroReadByte)

	// 第一轮正常读到 vout
	refreshStatusSnapshot(b)
	if out := cachedStatus(b); !out["ok"].(bool) {
		t.Fatal("首轮正常采样应 ok")
	}

	// 后续 VOUT 读失败 (其它仍可读), 并把 vout 最后成功时间改到过期,
	// 模拟"连续失败超过阈值"。
	dropVout := func(bus *Bus, cmd byte) *uint16 {
		if cmd == Cmd["READ_VOUT"] || cmd == Cmd["VOUT_MODE"] {
			return nil
		}
		return goodReadWord(bus, cmd)
	}
	setReadWordOverride(dropVout)
	setFieldFreshAt("vout", time.Now().Add(-(FieldStaleAge + time.Second)))

	refreshStatusSnapshot(b)
	out := cachedStatus(b)
	if ok, _ := out["ok"].(bool); ok {
		t.Fatalf("VOUT 过期后应判 ok=false, got vout=%v", out["vout"])
	}
	sf, _ := out["stale_fields"].([]string)
	if !containsStr(sf, "vout") {
		t.Fatalf("应显式标出过期的 vout, stale_fields=%v", sf)
	}

	// 读数恢复: VOUT 重新可读 → ok 恢复 true
	setReadWordOverride(goodReadWord)
	refreshStatusSnapshot(b)
	out = cachedStatus(b)
	if ok, _ := out["ok"].(bool); !ok {
		t.Fatalf("VOUT 恢复后应判 ok=true, got vout=%v", out["vout"])
	}
}

// 自动总线复位: 连续 busResetAfterFails 轮整轮失败 (核心字段全空) 后调用一次 busReset,
// 复位成功则清零计数; 复位失败则不清零、下一轮继续重试。
func TestAutoBusResetAfterConsecutiveFailures(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	// 全部读失败 → coreReadable=false → 每轮都走失败计数
	setReadWordOverride(func(bus *Bus, cmd byte) *uint16 { return nil })
	setReadByteOverride(nilReadByte)

	var calls atomic.Int32
	setBusResetHook(func(bus *Bus) error {
		calls.Add(1)
		return nil // 复位成功
	})

	for i := 0; i < busResetAfterFails; i++ {
		refreshStatusSnapshot(b)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("连续 %d 次失败应触发 1 次 busReset, got %d", busResetAfterFails, got)
	}
	if c := statusFailCount.Load(); c != 0 {
		t.Fatalf("复位成功后计数应清零, got %d", c)
	}

	// 再来 busResetAfterFails 次失败 → 再触发 1 次
	for i := 0; i < busResetAfterFails; i++ {
		refreshStatusSnapshot(b)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("再连续失败应再触发 1 次, got %d", got)
	}
}

// 自动总线复位失败不清零、继续重试; 一旦有成功读则立即清零且不复位。
func TestAutoBusResetFailureRetriesAndSuccessClears(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	setReadWordOverride(func(bus *Bus, cmd byte) *uint16 { return nil })
	setReadByteOverride(nilReadByte)

	var calls atomic.Int32
	setBusResetHook(func(bus *Bus) error {
		calls.Add(1)
		return errors.New("high load") // 复位失败
	})

	// 3 次失败: 第 3 次触发复位 (失败, 不清零)
	for i := 0; i < busResetAfterFails; i++ {
		refreshStatusSnapshot(b)
	}
	if calls.Load() != 1 {
		t.Fatalf("应触发 1 次复位, got %d", calls.Load())
	}
	if c := statusFailCount.Load(); c != int32(busResetAfterFails) {
		t.Fatalf("复位失败不应清零计数, got %d", c)
	}

	// 第 4 次失败: 计数 4 ≥ 阈值 → 再触发一次 (仍失败)
	refreshStatusSnapshot(b)
	if calls.Load() != 2 {
		t.Fatalf("复位失败后下一轮应继续重试, got %d", calls.Load())
	}

	// 切回正常采样: 成功读应立即清零、且不再触发复位
	setReadWordOverride(goodReadWord)
	setReadByteOverride(zeroReadByte)
	calls.Store(0)
	refreshStatusSnapshot(b)
	if calls.Load() != 0 {
		t.Fatalf("成功读不应触发 busReset, got %d", calls.Load())
	}
	if c := statusFailCount.Load(); c != 0 {
		t.Fatalf("成功读后计数应清零, got %d", c)
	}
	if out := cachedStatus(b); !out["ok"].(bool) {
		t.Fatal("恢复正常采样后应判 ok")
	}
}

// 健康判定不沿用其它寄存器时间: fault 列表为空但关键寄存器 (FANS) 缺失 → 不得判 ok。
// 对应 luodaoyi 评审项: snapshotOK 不得把"只读到部分寄存器时的空故障列表"当作正常。
func TestSnapshotOKRejectsPartialMissingStatusRegs(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	snap := map[string]any{
		"vout":        12.0,
		"status_regs": map[string]any{"fault": []string{}},
	}
	setFieldFreshAt("vout", now)
	setFieldFreshAt("status_raw", now)
	// 只标记除 FANS 外的寄存器新鲜 (模拟 FANS 持续不可读)
	for _, name := range requiredStatusRegs {
		if name == "STATUS_FANS" {
			continue
		}
		setFieldFreshAt(statusRegFreshKey(name), now)
	}
	if snapshotOK(snap, now) {
		t.Fatal("关键状态寄存器 (FANS) 缺失时不应判 ok, 即使 fault 列表为空")
	}
	// 补齐后 → ok
	setFieldFreshAt(statusRegFreshKey("STATUS_FANS"), now)
	if !snapshotOK(snap, now) {
		t.Fatal("全部关键寄存器新鲜且无故障应判 ok")
	}
}

// 部分关键状态寄存器缺失 (端到端): 只有 STATUS_FANS 持续读不到, 其它都可读 →
// snapshotOK 不得把空故障列表当正常, 应标出缺失寄存器且原始字节为 null (未知)。
func TestRefreshSnapshotPartialStatusRegsUnreadableNotOK(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	setReadWordOverride(goodReadWord)
	setReadByteOverride(dropFansReadByte) // 仅 STATUS_FANS 读失败

	refreshStatusSnapshot(b)
	out := cachedStatus(b)
	if ok, _ := out["ok"].(bool); ok {
		t.Fatalf("部分状态寄存器 (FANS) 不可读时应判 ok=false, vout=%v", out["vout"])
	}
	sf, _ := out["stale_fields"].([]string)
	if !containsStr(sf, statusRegFreshKey("STATUS_FANS")) {
		t.Fatalf("应标出缺失的 FANS 寄存器, stale_fields=%v", sf)
	}
	// 首次缺失属"未知": unknown_fields 也应含 FANS (三态区分之"未知")
	uf, _ := out["unknown_fields"].([]string)
	if !containsStr(uf, statusRegFreshKey("STATUS_FANS")) {
		t.Fatalf("首次缺失的 FANS 应列入 unknown_fields (未知), got %v", uf)
	}
	// 不沿用其它寄存器时间: 可读寄存器不应被标过期
	for _, name := range requiredStatusRegs {
		if name == "STATUS_FANS" {
			continue
		}
		if containsStr(sf, statusRegFreshKey(name)) {
			t.Fatalf("%s 可读不应标过期, stale_fields=%v", name, sf)
		}
	}
	// FANS 原始字节应为 null (未知), 不是 0 或上一轮值
	regs, _ := out["status_regs"].(map[string]any)
	if v := regs["fan"]; v != nil {
		t.Fatalf("FANS 不可读时原始字节应为 null, got %v", v)
	}
}

// 部分关键寄存器恢复可读: ok 从 false 恢复 true, 缺失寄存器不再标过期 (恢复回归)。
func TestRefreshSnapshotPartialStatusRegsRecovers(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	setReadWordOverride(goodReadWord)
	setReadByteOverride(dropFansReadByte)

	refreshStatusSnapshot(b)
	if out := cachedStatus(b); out["ok"].(bool) {
		t.Fatal("FANS 不可读时应 ok=false")
	}

	// 恢复: FANS 重新可读
	setReadByteOverride(zeroReadByte)
	refreshStatusSnapshot(b)
	out := cachedStatus(b)
	if ok, _ := out["ok"].(bool); !ok {
		t.Fatalf("FANS 恢复可读后应判 ok=true, got ok=%v vout=%v", out["ok"], out["vout"])
	}
	sf, _ := out["stale_fields"].([]string)
	if containsStr(sf, statusRegFreshKey("STATUS_FANS")) {
		t.Fatalf("恢复后 FANS 不应再标过期, stale_fields=%v", sf)
	}
	uf, _ := out["unknown_fields"].([]string)
	if containsStr(uf, statusRegFreshKey("STATUS_FANS")) {
		t.Fatalf("恢复后 FANS 不应再列为未知, unknown_fields=%v", uf)
	}
}

// 三态区分: 正常(新鲜可读) / 未知(首次缺失, 进 unknown_fields) / 过期(曾读到后缺失, 仅进 stale_fields)。
// 对应 luodaoyi 评审项: 首次缺失必须标出, 且与"曾读到后过期"可区分。
func TestStaleAndUnknownFieldsThreeStates(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	// FANS 曾读到但已过期; IOUT 从未读到且本轮缺失; 其余寄存器新鲜可读。
	setFieldFreshAt(statusRegFreshKey("STATUS_FANS"), now.Add(-(FieldStaleAge + time.Second)))
	for _, name := range requiredStatusRegs {
		if name == "STATUS_FANS" || name == "STATUS_IOUT" {
			continue
		}
		setFieldFreshAt(statusRegFreshKey(name), now)
	}
	regs := map[string]any{"fault": []string{}}
	for name, key := range statusRegKeys {
		switch name {
		case "STATUS_FANS", "STATUS_IOUT":
			regs[key] = nil // 本轮缺失
		default:
			regs[key] = "00"
		}
	}
	snap := map[string]any{"status_regs": regs}

	sf := staleFieldListWithMissing(snap, now, firstMissingStatusRegs(snap))
	uf := firstMissingStatusRegs(snap)
	// 过期: FANS 在 stale_fields, 不在 unknown_fields
	if !containsStr(sf, statusRegFreshKey("STATUS_FANS")) {
		t.Fatalf("过期的 FANS 应在 stale_fields, got %v", sf)
	}
	if containsStr(uf, statusRegFreshKey("STATUS_FANS")) {
		t.Fatalf("曾读到的 FANS 不应列为未知, unknown_fields=%v", uf)
	}
	// 未知: IOUT 首次缺失, 同时在 stale_fields (标出缺项) 与 unknown_fields
	if !containsStr(uf, statusRegFreshKey("STATUS_IOUT")) {
		t.Fatalf("首次缺失的 IOUT 应在 unknown_fields, got %v", uf)
	}
	if !containsStr(sf, statusRegFreshKey("STATUS_IOUT")) {
		t.Fatalf("首次缺失的 IOUT 也应在 stale_fields, got %v", sf)
	}
	// 正常: 新鲜可读的寄存器两个列表都不应出现
	for _, name := range requiredStatusRegs {
		if name == "STATUS_FANS" || name == "STATUS_IOUT" {
			continue
		}
		if containsStr(sf, statusRegFreshKey(name)) || containsStr(uf, statusRegFreshKey(name)) {
			t.Fatalf("%s 新鲜可读不应被标出, stale=%v unknown=%v", name, sf, uf)
		}
	}
}

// 未配置总线不触发自动复位: 周期性刷新不应让未配置主机触碰 GPIO (coderabbit 评审项)。
func TestNoAutoResetWhenNotConfigured(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	b.setConfigured(false) // 未配置 PSCL/PSDA
	var calls atomic.Int32
	setBusResetHook(func(bus *Bus) error { calls.Add(1); return nil })
	for i := 0; i < busResetAfterFails+2; i++ {
		refreshStatusSnapshot(b)
	}
	if calls.Load() != 0 {
		t.Fatalf("未配置总线不应触发自动复位, got %d 次", calls.Load())
	}
	if c := statusFailCount.Load(); c != 0 {
		t.Fatalf("未配置总线不应累计失败计数, got %d", c)
	}
}

// 读失败的寄存器保留上一轮锁存故障: 单次读失败不应清除已置位的故障显示 (coderabbit 评审项)。
func TestMergeSnapshotPreservesLatchedFaultOnReadFailure(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	prev := map[string]any{"status_regs": map[string]any{
		"temp": "50", "fault": []string{"ot"}, "warn": []string{},
	}}
	cur := map[string]any{"status_regs": map[string]any{
		"temp": nil, "fault": []string{}, "warn": []string{}, // 本轮温度寄存器读失败
	}}
	out := mergeSnapshot(prev, cur, now)
	f, _ := out["status_regs"].(map[string]any)["fault"].([]string)
	if !containsStr(f, "ot") {
		t.Fatalf("温度寄存器读失败时应保留上一轮 ot 故障, fault=%v", f)
	}
}

// 成功读回零则清除故障: 本轮温度寄存器读到 0 → 不再保留上一轮 ot。
func TestMergeSnapshotClearsFaultWhenReadZero(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	prev := map[string]any{"status_regs": map[string]any{
		"temp": "50", "fault": []string{"ot"}, "warn": []string{},
	}}
	cur := map[string]any{"status_regs": map[string]any{
		"temp": "00", "fault": []string{}, "warn": []string{}, // 本轮读到 0
	}}
	out := mergeSnapshot(prev, cur, now)
	f, _ := out["status_regs"].(map[string]any)["fault"].([]string)
	if containsStr(f, "ot") {
		t.Fatalf("温度寄存器成功读到 0 后应清除 ot 故障, fault=%v", f)
	}
}

// 派生字段必须按合并后的基础遥测重算, 不能独立回填旧值 (coderabbit 评审项)。
func TestMergeSnapshotRecomputesDerivedFields(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	prev := map[string]any{
		"pin": 100.0, "pout": 80.0, "efficiency": 80.0,
		"vin": 230.0, "iin": 0.5, "pf": 0.7, "vout_calc": 12.0, "iout": 6.6,
	}
	cur := map[string]any{
		"pin": 200.0, "pout": nil, "efficiency": nil,
		"vin": 230.0, "iin": 0.5, "pf": nil, "vout_calc": nil, "iout": 6.6,
	}
	setFieldFreshAt("pin", now)
	setFieldFreshAt("pout", now) // 有效期内: pout 回填 80 → 效率按 80/200 重算
	out := mergeSnapshot(prev, cur, now)
	if e, _ := out["efficiency"].(float64); e != 40 {
		t.Fatalf("效率应按合并后的 pin/pout 重算为 40, got %v", out["efficiency"])
	}
	// pout 过期不再回填 → 派生字段留空, 不能沿用上一轮 80
	resetFieldFresh()
	setFieldFreshAt("pin", now)
	setFieldFreshAt("pout", now.Add(-(FieldStaleAge + time.Second)))
	cur2 := map[string]any{
		"pin": 200.0, "pout": nil, "efficiency": nil,
		"vin": 230.0, "iin": 0.5, "pf": nil, "vout_calc": nil, "iout": 6.6,
	}
	out2 := mergeSnapshot(prev, cur2, now)
	if out2["efficiency"] != nil {
		t.Fatalf("pout 过期时效率应留空, got %v", out2["efficiency"])
	}
}

// 健康判定只认实测 vout: 推算值不能掩盖实测 0V (asura 评审项)。
func TestSnapshotOKUsesMeasuredVout(t *testing.T) {
	resetFieldFresh()
	now := time.Now()
	snap := map[string]any{
		"vout": 12.0, "vout_measured": 0.0,
		"status_regs": map[string]any{"fault": []string{}},
	}
	setFieldFreshAt("vout", now)
	setFieldFreshAt("status_raw", now)
	markAllStatusRegsFresh(now)
	if snapshotOK(snap, now) {
		t.Fatal("实测 0V + 推算 12V 不应判 ok")
	}
	snap["vout_measured"] = 12.0
	if !snapshotOK(snap, now) {
		t.Fatal("实测 12V 且寄存器无故障应判 ok")
	}
}

// 状态字全零但详细寄存器报故障: 重读状态字非零时必须保留故障并采用新状态字
// (coderabbit/asura 评审项)。
func TestReadAllReReadStatusWordKeepsFault(t *testing.T) {
	resetSnapshotState(t)
	b := newConfiguredTestBus(t)
	var swCalls atomic.Int32
	setReadWordOverride(func(bus *Bus, cmd byte) *uint16 {
		switch cmd {
		case Cmd["STATUS_WORD"]:
			if swCalls.Add(1) == 1 {
				return u16p(0x0000) // 首次读到零
			}
			return u16p(0x8000) // 读完详细寄存器后重读到真实输出故障
		case Cmd["READ_VOUT"]:
			return u16p(0x1800) // 12V
		case Cmd["VOUT_MODE"]:
			return u16p(0x0017)
		}
		return nil
	})
	setReadByteOverride(func(bus *Bus, cmd byte) *uint8 {
		if cmd == Cmd["STATUS_VOUT"] {
			return u8p(0x80) // bit7 输出过压故障
		}
		return u8p(0)
	})
	out := readAll(b)
	regs, _ := out["status_regs"].(map[string]any)
	f, _ := regs["fault"].([]string)
	if !containsStr(f, "vout_ov") {
		t.Fatalf("重读状态字非零时应保留输出过压故障, fault=%v", f)
	}
	if out["status_raw"] != "8000" {
		t.Fatalf("应采用重读到的状态字 8000, got %v", out["status_raw"])
	}
}
