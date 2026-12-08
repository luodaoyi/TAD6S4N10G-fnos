package crpsump

import "fmt"

// 详细状态寄存器 (STATUS_VOUT 等) 的位定义与解码。
//
// 这些寄存器是"锁存型"故障位: 置位后一直保持, 读到即视为已读。页面只做展示,
// 与 STATUS_WORD 一起每 3 秒刷新一轮, 故障发生时由 SMBALERT# 监测立即刷新。
//
// 位定义依据 PMBus 规范; POUT_OP 使用厂商扩展位 (Murata/多数 CRPS 实现):
// STATUS_IOUT bit0=过功率告警, bit1=过功率故障, bit7=输出过流故障, bit5=输出过流告警。

type statusBitDef struct {
	Reg  string // Cmd 表里的寄存器名
	Bit  uint
	ID   string // 前端芯片标识
	Kind string // warn=告警寄存器 / fault=故障寄存器
}

var statusBitDefs = []statusBitDef{
	{"STATUS_INPUT", 5, "vin_uv", "warn"},
	{"STATUS_INPUT", 6, "vin_ov", "warn"},
	{"STATUS_INPUT", 4, "vin_uv", "fault"},
	{"STATUS_INPUT", 7, "vin_ov", "fault"},

	{"STATUS_VOUT", 5, "vout_uv", "warn"},
	{"STATUS_VOUT", 6, "vout_ov", "warn"},
	{"STATUS_VOUT", 4, "vout_uv", "fault"},
	{"STATUS_VOUT", 7, "vout_ov", "fault"},

	{"STATUS_IOUT", 5, "iout_oc", "warn"},
	{"STATUS_IOUT", 0, "pout_op", "warn"},
	{"STATUS_IOUT", 7, "iout_oc", "fault"},
	{"STATUS_IOUT", 1, "pout_op", "fault"},

	{"STATUS_TEMPERATURE", 6, "ot", "warn"},
	{"STATUS_TEMPERATURE", 7, "ot", "fault"},

	{"STATUS_FANS", 5, "fan", "warn"},
	{"STATUS_FANS", 7, "fan", "fault"},

	{"STATUS_CML", 4, "memory", "fault"},
	{"STATUS_CML", 1, "comm", "fault"},
}

// 状态寄存器名 -> JSON 字段名 (原始字节, 供排查)
var statusRegKeys = map[string]string{
	"STATUS_VOUT":        "vout",
	"STATUS_IOUT":        "iout",
	"STATUS_INPUT":       "input",
	"STATUS_TEMPERATURE": "temp",
	"STATUS_CML":         "cml",
	"STATUS_FANS":        "fan",
}

// requiredStatusRegs 是健康判定 (snapshotOK) 所需的全部详细状态寄存器。
// 这些寄存器都可能含锁存故障位, 缺失任一就无法确认"无故障" → 不得判正常。
// 每个寄存器独立记新鲜度 (key 见 statusRegFreshKey), 读失败的寄存器不沿用其它寄存器
// 的时间, 其原始字节在前端显示为 null (未知)。
var requiredStatusRegs = []string{
	"STATUS_VOUT", "STATUS_IOUT", "STATUS_INPUT",
	"STATUS_TEMPERATURE", "STATUS_FANS", "STATUS_CML",
}

// statusRegFreshKey 返回某状态寄存器在 fieldFresh 中的记时 key。
func statusRegFreshKey(name string) string { return "status_regs:" + name }

// readStatusRegs 读一轮详细状态寄存器; 读失败的寄存器记 nil (不影响其它项)
func readStatusRegs(b *Bus) map[string]*uint8 {
	regs := make(map[string]*uint8, len(statusRegKeys))
	for name := range statusRegKeys {
		regs[name] = b.readByte(Cmd[name])
	}
	return regs
}

// decodeStatusRegs 把寄存器位译为前端可直接渲染的结构:
// warn/fault 为置位项 ID 列表, vout/... 为原始字节, psok/vout_ready 为电源状态。
//
// 摘要异常折叠 (asura 四审): STATUS_WORD 的 bit12 OTHER 与 bit8 MFR_SPECIFIC 在 PMBus
// 规范里没有对应的 detail 状态寄存器, 单看 status_regs.fault 永远看不到; bit11 POWER_GOOD#
// 低有效表示电源输出未就绪, 仅设 psok=false 不够 (snapshotOK 之前忽略了 psok)。
// 置位时追加到 fault 列表, 让 okFlag/snapshotOK 以及前端 banner 都能看到。
func decodeStatusRegs(regs map[string]*uint8, sw *uint16, vout *float64) map[string]any {
	warn := []string{}
	fault := []string{}
	for _, d := range statusBitDefs {
		v := regs[d.Reg]
		if v == nil || *v&(1<<d.Bit) == 0 {
			continue
		}
		if d.Kind == "warn" {
			warn = append(warn, d.ID)
		} else {
			fault = append(fault, d.ID)
		}
	}
	out := map[string]any{"warn": warn, "fault": fault}
	for name, key := range statusRegKeys {
		if v := regs[name]; v != nil {
			out[key] = fmt.Sprintf("%02X", *v)
		} else {
			out[key] = nil
		}
	}
	if sw != nil {
		// POWER_GOOD# 为低有效: bit11 置位表示电源输出未就绪
		out["psok"] = *sw&0x0800 == 0
		// VOUT bit15 置位表示输出有故障; 另需读到实际电压 > 0
		out["vout_ready"] = *sw&0x8000 == 0 && vout != nil && *vout > 0
		// 摘要异常位: OTHER (bit12) / MFR_SPECIFIC (bit8) 无 detail 寄存器覆盖
		// —— 置位时追加 fault, 让 okFlag/snapshotOK 以及前端 banner 都能识别
		if *sw&0x1000 != 0 {
			fault = append(fault, "summary_other")
		}
		if *sw&0x0100 != 0 {
			fault = append(fault, "summary_mfr")
		}
		if *sw&0x0800 != 0 {
			// POWER_GOOD# 低: 电源输出未就绪, 视作状态异常 (非 detail 寄存器故障)
			warn = append(warn, "pgood_low")
		}
		out["warn"] = warn
		out["fault"] = fault
	} else {
		// 状态字读失败 (或丢帧被丢弃): 用实测输出电压推断, 保证字段始终存在且不误报故障
		ready := vout != nil && *vout > 1
		out["psok"] = ready
		out["vout_ready"] = ready
	}
	return out
}

// strSliceContains 判断字符串切片是否含某元素 (生产代码用; 测试文件的 containsStr 独立)。
func strSliceContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// preserveLatchedStatus 对本轮读失败的寄存器, 把上一轮已锁存的 fault/warn 位保留到当前结果。
// 锁存故障位置位后应保持, 直到成功读到该寄存器且该位清零; 读失败 (nil) 不等于"无故障"。
func preserveLatchedStatus(cr, pr map[string]any, failed map[string]bool) {
	if len(failed) == 0 {
		return
	}
	curFault, _ := cr["fault"].([]string)
	curWarn, _ := cr["warn"].([]string)
	prevFault, _ := pr["fault"].([]string)
	prevWarn, _ := pr["warn"].([]string)
	for _, d := range statusBitDefs {
		if !failed[d.Reg] {
			continue
		}
		if d.Kind == "fault" {
			if strSliceContains(prevFault, d.ID) && !strSliceContains(curFault, d.ID) {
				curFault = append(curFault, d.ID)
			}
		} else {
			if strSliceContains(prevWarn, d.ID) && !strSliceContains(curWarn, d.ID) {
				curWarn = append(curWarn, d.ID)
			}
		}
	}
	cr["fault"] = curFault
	cr["warn"] = curWarn
}
