package crpsump

import "testing"

// FAN_COMMAND_1 读回值换算: 低字节百分比有效, 高字节非 0 或越界时不显示错值
func TestFanCmdPercent(t *testing.T) {
	u16 := func(v uint16) *uint16 { return &v }
	if got := fanCmdPercent(nil); got != nil {
		t.Fatalf("nil 应返回 nil, 得到 %v", *got)
	}
	if got := fanCmdPercent(u16(0x0064)); got == nil || *got != 100 {
		t.Fatalf("0x0064 应为 100%%, 得到 %v", got)
	}
	if got := fanCmdPercent(u16(0x0021)); got == nil || *got != 33 {
		t.Fatalf("0x0021 应为 33%%, 得到 %v", got)
	}
	if got := fanCmdPercent(u16(0x0000)); got == nil || *got != 0 {
		t.Fatalf("0x0000 应为 0%%, 得到 %v", got)
	}
	// 高字节非 0 (疑似 LINEAR11 编码) 与低字节越界均视为无效
	if got := fanCmdPercent(u16(0x0A64)); got != nil {
		t.Fatalf("高字节非 0 应返回 nil, 得到 %d", *got)
	}
	if got := fanCmdPercent(u16(0x00FF)); got != nil {
		t.Fatalf("0x00FF 越界应返回 nil, 得到 %d", *got)
	}
}
