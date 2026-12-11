package crpsump

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------- SMBALERT# 告警监测 ----------------
//
// SMBALERT# 是 PMBus 的开漏、低有效中断线: 电源发现故障时把它拉低, 主机读过
// 状态寄存器后释放。相比 3 秒轮询 STATUS_WORD, 直接监测这根线能把告警响应压到
// 亚秒级, 并记录"告警发生/恢复"的完整时间线。
//
// 采样周期 200ms (单次 inb, 开销极小); 连续 alertStableSamples 次电平一致才认定
// 为有效变化, 滤掉电源插拔/线缆抖动造成的毛刺。

const (
	alertPollInterval  = 200 * time.Millisecond
	alertStableSamples = 2   // 连续同电平采样次数 (去抖)
	alertEventMax      = 100 // 事件历史上限
	alertAssertLevel   = 0   // 低电平 = 告警
)

// AlertEvent 一次告警边沿 (assert=拉低告警, clear=释放恢复)
type AlertEvent struct {
	Ts        int64    `json:"ts"`
	Type      string   `json:"type"`
	StatusRaw string   `json:"status_raw,omitempty"`
	Reasons   []string `json:"reasons,omitempty"`
}

// AlertMonitor 周期采样 SMBALERT# 并记录告警事件
type AlertMonitor struct {
	bus  *Bus
	path string // 事件落盘路径 (空=不落盘, 单测用)

	mu      sync.Mutex
	pin     string
	gen     uint64 // 针脚切换代次: SetPin 每次切换递增, sample 用它丢弃旧针脚的样本
	active  bool
	seen    bool
	raw     int // 最近一次采样电平
	stable  int // 已确认的稳定电平
	pending int // 连续与 raw 相同的采样次数
	events  []AlertEvent

	// fileMu 串行化落盘 (persist 与 Reset 共用), 防止 persist 已序列化的旧快照
	// 在 Reset 写入空历史后覆盖磁盘, 导致清空结果重启后复活 (coderabbit/asura 评审项)。
	fileMu sync.Mutex
}

// alertMon 是进程级 AlertMonitor 单例。
// 用 atomic.Pointer 替代裸 *AlertMonitor: attachAlert (http.go) 在刷新快照的 goroutine
// 里无锁读它, StartAlerts 同步写它, 两个路径必须有 happens-before, 否则数据竞争或
// 快照里 transiently alert.enabled=false (asura 审计指出 backend/crpsump/main.go 先启
// StartStatusRefresher goroutine 再调 StartAlerts, 裸包变量无任何同步)。
var alertMon atomic.Pointer[AlertMonitor]

// StartAlerts 初始化并启动 SMBALERT# 监测。
// 监测针脚取自 Bus 已加载的配置 (启动时 main 先调 SetAlertPin), 否则重启后监测会失效;
// path 非空时读取/保存历史事件。
func StartAlerts(bus *Bus, path string) *AlertMonitor {
	m := &AlertMonitor{bus: bus, path: path, pin: bus.alertPinName()}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			var f struct {
				Events []AlertEvent `json:"events"`
			}
			if json.Unmarshal(data, &f) == nil {
				m.events = trimAlertEvents(f.Events)
			}
		}
	}
	alertMon.Store(m)
	go m.loop()
	return m
}

// loop 周期采样, 永不退出 (与 StartStatusRefresher 同风格, 随进程结束)
func (m *AlertMonitor) loop() {
	t := time.NewTicker(alertPollInterval)
	defer t.Stop()
	for range t.C {
		m.sample()
	}
}

// sample 读一次电平并处理去抖与边沿
func (m *AlertMonitor) sample() {
	m.mu.Lock()
	pin, gen := m.pin, m.gen
	m.mu.Unlock()
	if pin == "" {
		return
	}
	lvl, ok := m.bus.readAlertLevel(pin)
	if !ok {
		return
	}
	m.mu.Lock()
	// 读电平期间 SetPin 切换了针脚: 旧针脚样本不能作为新针脚的基线
	// (用代次而不仅是针脚名, 才能识别 A→B→A 的快速切换)。
	if m.pin != pin || m.gen != gen {
		m.mu.Unlock()
		return
	}
	if !m.seen { // 首帧只建立基线, 不把启动时已存在的告警当作新事件
		m.seen, m.raw, m.stable, m.pending = true, lvl, lvl, 1
		m.active = lvl == alertAssertLevel
		m.mu.Unlock()
		return
	}
	if lvl != m.raw {
		m.raw, m.pending = lvl, 1
		m.mu.Unlock()
		return
	}
	m.pending++
	if m.pending < alertStableSamples || lvl == m.stable {
		m.mu.Unlock()
		return
	}
	m.stable = lvl
	m.active = lvl == alertAssertLevel
	m.mu.Unlock()
	m.recordEdge(lvl)
}

// recordEdge 记录一次告警边沿; 拉低时立即读 STATUS_WORD 并刷新整页快照
func (m *AlertMonitor) recordEdge(lvl int) {
	// bus 未配置时不得做任何 PMBus 读取 —— 避免 initCrps 用 Pin21 触发的 assertion
	// 去驱动默认 Pin19/Pin20 (asura 二审: Alert assertions drive GPIO before bus configured)
	if !m.bus.isConfigured() {
		Logf("SMBALERT# 忽略: bus 未 configured")
		return
	}
	ev := AlertEvent{Ts: time.Now().Unix(), Type: "clear"}
	if lvl == alertAssertLevel {
		ev.Type = "assert"
		// 与状态轮询共用同一套垃圾状态字校验: FF00/FF0F/1F00 这类丢帧值重读一次,
		// 仍无效时只记"状态字不可用", 不把垃圾帧当故障原因写进历史 (coderabbit/asura 评审项)。
		sw, gap := m.bus.readWordGap(Cmd["STATUS_WORD"])
		if sw != nil && statusWordGarbage(*sw) {
			NoteGarbageWordGap(gap)
			sw2, _ := m.bus.readWordGap(Cmd["STATUS_WORD"])
			if sw2 != nil && !statusWordGarbage(*sw2) {
				sw = sw2
			} else {
				sw = nil
			}
		}
		if sw != nil {
			ev.StatusRaw = fmt.Sprintf("%04X", *sw)
			ev.Reasons = decodeStatusWord(*sw)
		} else {
			ev.Reasons = []string{"状态字不可用"}
		}
		// 告警瞬间立即重读全部参数: 页面不必等 3s 后台周期才变红
		refreshStatusSnapshot(m.bus)
		Logf("SMBALERT# 告警: STATUS_WORD=%s (%s)", ev.StatusRaw, strings.Join(ev.Reasons, "、"))
	} else {
		Logf("SMBALERT# 恢复 (释放)")
	}
	m.mu.Lock()
	m.events = trimAlertEvents(append([]AlertEvent{ev}, m.events...))
	m.mu.Unlock()
	m.persist()
}

// SetPin 切换监测针脚 (空串=停用); 由 Bus 校验冲突并设置输入方向
func (m *AlertMonitor) SetPin(name string) (bool, string) {
	ok, msg := m.bus.SetAlertPin(name)
	if !ok {
		return ok, msg
	}
	m.mu.Lock()
	m.pin = name
	m.gen++ // 代次递增: 丢弃切换前读到的旧针脚样本
	m.seen = false
	m.active = false
	m.mu.Unlock()
	if name == "" {
		Logf("SMBALERT# 监测已停用")
	} else {
		Logf("SMBALERT# 监测针脚: %s", name)
	}
	return true, "ok"
}

// Snapshot 返回 /api/alerts 数据
func (m *AlertMonitor) Snapshot() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	events := make([]AlertEvent, len(m.events))
	copy(events, m.events)
	return map[string]any{
		"ok":      true,
		"enabled": m.pin != "",
		"pin":     m.pin,
		"active":  m.active,
		"events":  events,
		"count":   len(events),
	}
}

// Brief 返回并入 /api/status 的精简告警状态 (前端轮询不必额外请求 /api/alerts)
func (m *AlertMonitor) Brief() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	var lastTs int64
	for _, e := range m.events {
		if e.Type == "assert" {
			lastTs = e.Ts
			break
		}
	}
	return map[string]any{
		"enabled": m.pin != "",
		"pin":     m.pin,
		"active":  m.active,
		"count":   len(m.events),
		"last_ts": lastTs,
	}
}

// Reset 清空事件历史并落盘
func (m *AlertMonitor) Reset() error {
	// 与 persist 共用文件锁: 清空期间不能有在途的旧快照写盘把记录写回来
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	m.mu.Lock()
	m.events = nil
	m.mu.Unlock()
	if m.path == "" {
		return nil
	}
	data, _ := json.MarshalIndent(map[string]any{"events": []AlertEvent{}}, "", "  ")
	if err := os.WriteFile(m.path, data, 0644); err != nil {
		return err
	}
	return nil
}

// persist 事件历史落盘 (失败只记日志: 告警功能不因磁盘问题停摆)
func (m *AlertMonitor) persist() {
	if m.path == "" {
		return
	}
	// 串行化序列化+写盘: 先拿文件锁再取当前事件快照, 保证每个写者保存的都是最新状态,
	// 且 Reset 之后不会再有旧快照覆盖空历史。
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	m.mu.Lock()
	data, err := json.MarshalIndent(map[string]any{"events": m.events}, "", "  ")
	m.mu.Unlock()
	if err != nil {
		return
	}
	if err := os.WriteFile(m.path, data, 0644); err != nil {
		Logf("告警记录写盘失败 (%s): %v", m.path, err)
	}
}

// trimAlertEvents 截断到上限 (保留最新)
func trimAlertEvents(evs []AlertEvent) []AlertEvent {
	if len(evs) > alertEventMax {
		return evs[:alertEventMax]
	}
	return evs
}

// decodeStatusWord 把 STATUS_WORD 位译为中文故障项 (PMBus 规范位定义)
func decodeStatusWord(sw uint16) []string {
	if sw == 0 {
		return []string{"无故障"}
	}
	bits := []struct {
		bit   uint
		label string
	}{
		{15, "输出电压故障"}, {14, "输出电流/功率故障"}, {13, "输入故障"},
		{12, "厂商自定义故障"}, {11, "POWER_GOOD 异常"}, {10, "风扇故障"},
		{9, "其它故障"}, {8, "未知故障"}, {7, "总线忙"}, {6, "输出关闭"},
		{5, "输出过压"}, {4, "输出过流"}, {3, "输入欠压"}, {2, "温度故障"},
		{1, "通信/存储/逻辑故障"}, {0, "未分类故障"},
	}
	var out []string
	for _, b := range bits {
		if sw&(1<<b.bit) != 0 {
			out = append(out, b.label)
		}
	}
	return out
}
