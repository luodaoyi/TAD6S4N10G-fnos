package crpsump

import (
	"reflect"
	"testing"
)

// ptr8 构造寄存器值指针 (单测注入用)
func ptr8(v uint8) *uint8 { return &v }

// f64 构造浮点指针 (VOUT 读数)
func f64(v float64) *float64 { return &v }

// 全零寄存器: 无告警/故障, PSOK 与输出就绪均为正常
func TestDecodeStatusRegsAllClear(t *testing.T) {
	regs := map[string]*uint8{
		"STATUS_VOUT": ptr8(0), "STATUS_IOUT": ptr8(0), "STATUS_INPUT": ptr8(0),
		"STATUS_TEMPERATURE": ptr8(0), "STATUS_CML": ptr8(0), "STATUS_FANS": ptr8(0),
	}
	sw := uint16(0)
	d := decodeStatusRegs(regs, &sw, f64(12))
	if len(d["warn"].([]string)) != 0 || len(d["fault"].([]string)) != 0 {
		t.Fatalf("全零应无告警/故障: %v", d)
	}
	if d["psok"] != true || d["vout_ready"] != true {
		t.Fatalf("状态应为正常: psok=%v vout_ready=%v", d["psok"], d["vout_ready"])
	}
	if d["vout"] != "00" || d["input"] != "00" {
		t.Fatalf("原始字节应格式化两位十六进制: %v", d)
	}
}

// 告警与故障分组: 输入欠压告警 bit5 / 输入过压故障 bit7
func TestDecodeStatusRegsInputBits(t *testing.T) {
	regs := map[string]*uint8{"STATUS_INPUT": ptr8(0x20)}
	d := decodeStatusRegs(regs, nil, nil)
	if !reflect.DeepEqual(d["warn"], []string{"vin_uv"}) {
		t.Fatalf("bit5 应为输入欠压告警, 得到 %v", d["warn"])
	}
	regs["STATUS_INPUT"] = ptr8(0x80)
	d = decodeStatusRegs(regs, nil, nil)
	if !reflect.DeepEqual(d["fault"], []string{"vin_ov"}) {
		t.Fatalf("bit7 应为输入过压故障, 得到 %v", d["fault"])
	}
}

// 输出过流/过功率: IOUT bit7 故障, bit5 告警; POUT_OP bit1 故障, bit0 告警
func TestDecodeStatusRegsOutputBits(t *testing.T) {
	regs := map[string]*uint8{"STATUS_IOUT": ptr8(0x80)}
	d := decodeStatusRegs(regs, nil, nil)
	if !reflect.DeepEqual(d["fault"], []string{"iout_oc"}) {
		t.Fatalf("bit7 应为输出过流故障, 得到 %v", d["fault"])
	}
	regs["STATUS_IOUT"] = ptr8(0x20)
	d = decodeStatusRegs(regs, nil, nil)
	if !reflect.DeepEqual(d["warn"], []string{"iout_oc"}) {
		t.Fatalf("bit5 应为输出过流告警, 得到 %v", d["warn"])
	}
	regs["STATUS_IOUT"] = ptr8(0x03)
	d = decodeStatusRegs(regs, nil, nil)
	if !reflect.DeepEqual(d["warn"], []string{"pout_op"}) || !reflect.DeepEqual(d["fault"], []string{"pout_op"}) {
		t.Fatalf("bit0/bit1 应为过功率告警+故障, 得到 warn=%v fault=%v", d["warn"], d["fault"])
	}
}

// 温度、风扇与通信类故障
func TestDecodeStatusRegsTempFanCML(t *testing.T) {
	regs := map[string]*uint8{
		"STATUS_TEMPERATURE": ptr8(0x80),
		"STATUS_FANS":        ptr8(0x20),
		// 0x12 = bit1 (invalid/unsupported data) + bit4 (processor fault)
		// PMBus 规范 STATUS_CML 映射 (asura 五审修正):
		//   bit1=invalid_data, bit3=memory, bit4=processor, bit6=comm
		"STATUS_CML": ptr8(0x12),
	}
	d := decodeStatusRegs(regs, nil, nil)
	f, _ := d["fault"].([]string)
	if len(f) != 3 || !containsStr(f, "ot") || !containsStr(f, "invalid_data") || !containsStr(f, "processor") {
		t.Fatalf("故障项应为 OT + invalid_data + processor, 得到 %v", f)
	}
	if !reflect.DeepEqual(d["warn"], []string{"fan"}) {
		t.Fatalf("风扇 bit5 应为告警, 得到 %v", d["warn"])
	}
	// STATUS_FANS_1_2 (0x81) 的 FAN2 位: bit6=FAN2_FAULT, bit4=FAN2_WARNING
	regs["STATUS_FANS"] = ptr8(0x40)
	if f2, _ := decodeStatusRegs(regs, nil, nil)["fault"].([]string); !containsStr(f2, "fan") {
		t.Fatalf("风扇 bit6 应为故障, 得到 %v", f2)
	}
	regs["STATUS_FANS"] = ptr8(0x10)
	if w2, _ := decodeStatusRegs(regs, nil, nil)["warn"].([]string); !containsStr(w2, "fan") {
		t.Fatalf("风扇 bit4 应为告警, 得到 %v", w2)
	}
}

// PSOK 与 VoutReady 取自 STATUS_WORD 且为低有效位
func TestDecodeStatusRegsPowerFlags(t *testing.T) {
	sw := uint16(0x0800) // POWER_GOOD# 置位 -> 电源未就绪
	d := decodeStatusRegs(nil, &sw, f64(12))
	if d["psok"] != false {
		t.Fatal("bit11 置位时 psok 应为 false")
	}
	sw = uint16(0x8000) // VOUT 故障位置位
	d = decodeStatusRegs(nil, &sw, f64(12))
	if d["vout_ready"] != false {
		t.Fatal("bit15 置位时 vout_ready 应为 false")
	}
	sw = uint16(0)
	if d := decodeStatusRegs(nil, &sw, f64(0)); d["vout_ready"] != false {
		t.Fatal("输出电压为 0 时 vout_ready 应为 false")
	}
	if d := decodeStatusRegs(nil, &sw, nil); d["vout_ready"] != false {
		t.Fatal("无 VOUT 读数时 vout_ready 应为 false")
	}
}
