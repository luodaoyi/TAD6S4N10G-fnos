package crpsump

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// decodeStatusWord 按 PMBus 位定义译出故障项
func TestDecodeStatusWord(t *testing.T) {
	if got := decodeStatusWord(0); len(got) != 1 || got[0] != "无故障" {
		t.Fatalf("0x0000 应为无故障, 得到 %v", got)
	}
	// bit15 输出电压 + bit9 其它 + bit6 输出关闭
	got := strings.Join(decodeStatusWord(0x8000|0x0200|0x0040), "、")
	for _, want := range []string{"输出电压故障", "其它故障", "输出关闭"} {
		if !strings.Contains(got, want) {
			t.Fatalf("解码缺少 %s: %s", want, got)
		}
	}
	// bit0 未分类故障单独置位也要有可读文案
	if got := strings.Join(decodeStatusWord(0x0001), "、"); got != "未分类故障" {
		t.Fatalf("0x0001 应译未分类故障, 得到 %s", got)
	}
}

// 告警针脚不得与 SCL/SDA 冲突, 合法时记录并可被总线切换拒绝
func TestSetAlertPinValidation(t *testing.T) {
	stubPortAvailable(t, true)
	b := NewBus("Pin19", "Pin20", false)
	if ok, _ := b.SetAlertPin("Pin19"); ok {
		t.Fatal("告警针脚与 SCL 相同应被拒绝")
	}
	if ok, _ := b.SetAlertPin("Nope"); ok {
		t.Fatal("非法针脚名应被拒绝")
	}
	if ok, msg := b.SetAlertPin("Pin21"); !ok {
		t.Fatalf("Pin21 应设置成功: %s", msg)
	}
	if b.alertPinName() != "Pin21" {
		t.Fatalf("告警针脚记录错误: %s", b.alertPinName())
	}
	// 告警针脚已占用: SCL/SDA 不得再切到该针脚
	if ok, msg := b.switchPin("Pin19", "Pin21"); ok {
		t.Fatalf("SDA 使用告警针脚应失败: %s", msg)
	}
	// 停用后可以重新当 SCL/SDA 用
	if ok, _ := b.SetAlertPin(""); !ok || b.alertPinName() != "" {
		t.Fatal("停用告警针脚失败")
	}
}

// 启动时 StartAlerts 必须接上 Bus 已配置的告警针脚, 否则重启后监测静默失效
func TestStartAlertsRestoresPin(t *testing.T) {
	stubPortAvailable(t, true)
	b := NewBus("Pin19", "Pin20", false)
	if ok, msg := b.SetAlertPin("Pin21"); !ok {
		t.Fatalf("Pin21 应设置成功: %s", msg)
	}
	old := alertMon.Load() // 保存原全局监控器, 用例结束后恢复, 避免污染其它用例
	m := StartAlerts(b, "") // StartAlerts 内部已 alertMon.Store(m), 无需再次赋值
	t.Cleanup(func() { alertMon.Store(old) })
	if m.Snapshot()["pin"] != "Pin21" {
		t.Fatalf("StartAlerts 应恢复告警针脚, 得到 %v", m.Snapshot()["pin"])
	}
	if m.Snapshot()["enabled"] != true {
		t.Fatal("恢复针脚后告警监测应为启用状态")
	}
}

// readAlertLevel 正确读出针脚电平 (mock 端口注入 0xA01 bit1)
func TestReadAlertLevel(t *testing.T) {
	stubPortAvailable(t, true)
	b := NewBus("Pin19", "Pin20", false)
	mock := newMockPIO()
	b.pio = mock
	port := GPPins["Pin21"].Port
	mock.readMask[port] = 1 << uint(GPPins["Pin21"].Bit) // 释放态/高
	if lvl, ok := b.readAlertLevel("Pin21"); !ok || lvl != 1 {
		t.Fatalf("高电平应读 1, 得到 %d ok=%v", lvl, ok)
	}
	mock.readMask[port] = 0 // 告警/低
	if lvl, ok := b.readAlertLevel("Pin21"); !ok || lvl != 0 {
		t.Fatalf("低电平应读 0, 得到 %d ok=%v", lvl, ok)
	}
	if _, ok := b.readAlertLevel("Nope"); ok {
		t.Fatal("非法针脚应返回 ok=false")
	}
}

// 告警监测: 去抖 + 拉低/释放各记一条事件
func TestAlertMonitorEdgeDetect(t *testing.T) {
	stubPortAvailable(t, true)
	b := NewBus("Pin19", "Pin20", false)
	mock := newMockPIO()
	b.pio = mock
	port := GPPins["Pin21"].Port
	// recordEdge 有 isConfigured guard (未配置总线不做 PMBus 读取), 本用例验证
	// 已配置态的事件记录, 须先将总线置为已配置 (asura 三审: 否则用例必然失败)
	b.setConfigured(true)
	m := &AlertMonitor{bus: b, pin: "Pin21"}

	mock.readMask[port] = 1 << uint(GPPins["Pin21"].Bit) // 起始释放态
	m.sample()
	if m.active {
		t.Fatal("起始高电平不得判为告警")
	}
	mock.readMask[port] = 0 // 拉低
	m.sample()
	if m.active {
		t.Fatal("单次采样不得立即确认 (去抖)")
	}
	m.sample() // 连续第二次才确认
	if !m.active {
		t.Fatal("连续两次低电平应确认告警")
	}
	m.mu.Lock()
	n := len(m.events)
	m.mu.Unlock()
	if n != 1 {
		t.Fatalf("拉低应记 1 条事件, 得到 %d", n)
	}
	// 毛刺: 单次回到高再回低不得产生新事件
	mock.readMask[port] = 1 << uint(GPPins["Pin21"].Bit)
	m.sample()
	mock.readMask[port] = 0
	m.sample()
	m.mu.Lock()
	n = len(m.events)
	m.mu.Unlock()
	if n != 1 {
		t.Fatalf("单次毛刺不应记录事件, 得到 %d 条", n)
	}
	// 真正恢复: 连续两次高
	mock.readMask[port] = 1 << uint(GPPins["Pin21"].Bit)
	m.sample()
	m.sample()
	if m.active {
		t.Fatal("连续两次高电平应恢复")
	}
	m.mu.Lock()
	n = len(m.events)
	m.mu.Unlock()
	// 事件 prepend (新事件在前, 见 alert.go:164), 所以顺序是:
	//   events[0] = close (后发生), events[1] = assert (先发生)
	if n != 2 || m.events[0].Type != "clear" || m.events[1].Type != "assert" {
		t.Fatalf("应记 assert+clear 两条事件, 得到 %d 条 (%+v)", n, m.events)
	}
}

// 未配置总线: recordEdge 的 isConfigured guard 必须丢弃边沿事件, 不做任何读取
func TestAlertMonitorUnconfiguredDropsEdges(t *testing.T) {
	stubPortAvailable(t, true)
	b := NewBus("Pin19", "Pin20", false) // configured=false
	mock := newMockPIO()
	b.pio = mock
	port := GPPins["Pin21"].Port
	mock.readMask[port] = 1 << uint(GPPins["Pin21"].Bit)
	m := &AlertMonitor{bus: b, pin: "Pin21"}
	m.sample()
	mock.readMask[port] = 0 // 拉低
	m.sample()
	m.sample() // 去抖确认 (active 会翻转, 但事件不得记录)
	m.mu.Lock()
	n := len(m.events)
	m.mu.Unlock()
	if n != 0 {
		t.Fatalf("未配置总线应丢弃全部边沿事件, 得到 %d 条", n)
	}
}

// POST /api/config 带冲突的告警针脚必须如实报失败, 合法时回显
func TestConfigAlertPinConflict(t *testing.T) {
	stubAdmin(t, true)
	stubPortAvailable(t, true)
	b := NewBus("Pin19", "Pin20", false)
	b.pio = newMockPIO()
	if ok, msg := b.reconfigure(nil, nil); !ok {
		t.Fatalf("reconfigure 失败: %s", msg)
	}
	srv := &AppServer{Bus: b}
	h := srv.APIHandler()

	req := httptest.NewRequest(http.MethodPost, "/api/crps/config",
		strings.NewReader(`{"alert_pin":"Pin19"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("冲突告警针脚应回 ok:false, 得到 %s", rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/crps/config",
		strings.NewReader(`{"alert_pin":"Pin21"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"alert_pin":"Pin21"`) {
		t.Fatalf("合法告警针脚应回显, 得到 %s", rec.Body.String())
	}
	if b.alertPinName() != "Pin21" {
		t.Fatalf("告警针脚未生效: %s", b.alertPinName())
	}
}
