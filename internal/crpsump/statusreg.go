package crpsump

import "fmt"

// 详细状态寄存器 (STATUS_VOUT 等) 的位定义与解码。
//
// 这些寄存器是"锁存型"故障位: 置位后一直保持, 读到即视为已读。页面只做展示,
// 与 STATUS_WORD 一起每 3 秒刷新一轮, 故障发生时由 SMBALERT# 监测立即刷新。
//
// 位定义依据 PMBus 规范 v1.3 Part II, 缺失的故障位 (如 IOUT_UC_FAULT/UT_FAULT 等)
// 已补齐, 否则它们会置位 STATUS_WORD 摘要位但 decodeStatusRegs 不会追加故障条目。

type statusBitDef struct {
	Reg  string // Cmd 表里的寄存器名
	Bit  uint
	ID   string // 前端芯片标识
	Kind string // warn=告警寄存器 / fault=故障寄存器
}

var statusBitDefs = []statusBitDef{
	// STATUS_INPUT PMBus v1.3 位定义:
	//   bit7=VIN_OV_FAULT, bit6=VIN_OV_WARNING
	//   bit5=VIN_UV_WARNING, bit4=VIN_UV_FAULT
	//   bit3=IN_OC_WARNING, bit2=IN_OC_FAULT
	//   bit1=IN_OP_WARNING (输入过功率, 不是过流 — asura 修正原错把 bit1 当 iin_oc)
	{"STATUS_INPUT", 5, "vin_uv", "warn"},
	{"STATUS_INPUT", 6, "vin_ov", "warn"},
	{"STATUS_INPUT", 4, "vin_uv", "fault"},
	{"STATUS_INPUT", 7, "vin_ov", "fault"},
	{"STATUS_INPUT", 3, "iin_oc", "warn"},  // IN_OC_WARNING
	{"STATUS_INPUT", 2, "iin_oc", "fault"},  // IN_OC_FAULT
	// bit1=IN_OP_WARNING 暂未映射 (前端无输入过功率 ID, 可后续扩展)

	// STATUS_VOUT: VOUT 欠压/过压
	{"STATUS_VOUT", 5, "vout_uv", "warn"},
	{"STATUS_VOUT", 6, "vout_ov", "warn"},
	{"STATUS_VOUT", 4, "vout_uv", "fault"},
	{"STATUS_VOUT", 7, "vout_ov", "fault"},

	// STATUS_IOUT: 输出过流/过功率, 以及欠流/低压过流 (PMBus 标准缺失位)
	{"STATUS_IOUT", 5, "iout_oc", "warn"},
	{"STATUS_IOUT", 0, "pout_op", "warn"},
	{"STATUS_IOUT", 7, "iout_oc", "fault"},
	{"STATUS_IOUT", 1, "pout_op", "fault"},
	{"STATUS_IOUT", 4, "iout_uc", "fault"},    // IOUT_UC_FAULT
	{"STATUS_IOUT", 6, "iout_oc_lv", "fault"},  // IOUT_OC_LV_FAULT

	// STATUS_TEMPERATURE: 过温 (OT) / 欠温 (UT)
	{"STATUS_TEMPERATURE", 6, "ot", "warn"},
	{"STATUS_TEMPERATURE", 7, "ot", "fault"},
	{"STATUS_TEMPERATURE", 4, "ut", "fault"}, // UT_FAULT (PMBus 标准缺失位)

	// STATUS_FANS_1_2 (0x81, PMBus 标准风扇状态; 注意 0x80 是 STATUS_MFR_SPECIFIC 不是风扇):
	//   bit7=FAN1_FAULT, bit6=FAN2_FAULT, bit5=FAN1_WARNING, bit4=FAN2_WARNING
	{"STATUS_FANS", 5, "fan", "warn"},  // FAN1_WARNING
	{"STATUS_FANS", 4, "fan", "warn"},  // FAN2_WARNING
	{"STATUS_FANS", 7, "fan", "fault"}, // FAN1_FAULT
	{"STATUS_FANS", 6, "fan", "fault"}, // FAN2_FAULT

	// STATUS_CML (0x7E) —— PMBus 1.3.1 Part II §10.2.4 / TI TPSM8D6C24 Table 7-77:
	//   bit6=IVD invalid_or_unsupported_data, bit4=MEM memory_fault,
	//   bit3=PROC_FLT processor/logic_core_fault, bit1=COMM comm_fault
	// bit5=PEC, bit7=IVC 未映射 (设备可能不实现, 按需扩展).
	{"STATUS_CML", 6, "invalid_data", "fault"},
	{"STATUS_CML", 4, "memory", "fault"},
	{"STATUS_CML", 3, "processor", "fault"},
	{"STATUS_CML", 1, "comm", "fault"},
}

// summaryFaultIDs 是 STATUS_WORD 中无 detail 寄存器覆盖的摘要异常位对应的 fault ID。
// 这些 ID 不来自 statusBitDefs (那些只覆盖有 detail 寄存器的位), 必须在
// preserveLatchedStatus 里独立处理才能在上一轮读失败/本轮 sw==nil 时保留锁存状态。
//
// PMBus STATUS_WORD 位定义 (bit15=MSB):
//   bit9  (0x0200) OTHER            → summary_other
//   bit8  (0x0100) UNKNOWN          → summary_unknown
//   bit12 (0x1000) MFR_SPECIFIC     → summary_mfr (厂商自定义, 无 detail 寄存器)
//
// 有 detail 寄存器覆盖的摘要位:
//   bit15 STATUS_VOUT / bit14 STATUS_IOUT / bit13 STATUS_INPUT / bit10 STATUS_FANS /
//   bit7  STATUS_CML / bit2 TEMPERATURE_FAULT → statusBitDefs 已覆盖
//
// bit5 VOUT_OV_FAULT / bit4 IOUT_OC_FAULT / bit3 INPUT_UV_FAULT → 这些是 detail 寄存器
// 摘要位, 分别对应 STATUS_VOUT bit7/6, STATUS_IOUT bit7/5, STATUS_INPUT bit5/4,
// 已由 statusBitDefs 覆盖, 不需在此列出 (asura 修正原错误映射)。
var summaryFaultIDs = []string{
	"summary_other", "summary_unknown", "summary_mfr",
}

// summaryWarnIDs 是 STATUS_WORD 中无 detail 寄存器覆盖的状态告警位对应的 warn ID。
// 目前仅 bit11 POWER_GOOD# 低有效时追加 pgood_low (非故障, 但影响 psok 判定)。
var summaryWarnIDs = []string{"pgood_low"}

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
// 摘要异常折叠 (asura 四/五审):
//   STATUS_WORD bit15/14/13/12/10/7 有对应的 detail 寄存器, 由 statusBitDefs 覆盖;
//   其余置位但无 detail 寄存器的摘要位 (OTHER/UNKNOWN/MEMORY), 追加到 fault 列表,
//   让 okFlag/snapshotOK 以及前端 banner 都能看到。
//
// 上一轮曾误将 bit12 (STATUS_TEMPERATURE, 有 detail 寄存器) 当作摘要异常追加 —— 导致
// 温度告警 (非故障) 被误报为故障。已修正为只处理真正无 detail 寄存器覆盖的位。
//
// sw==nil 时 (STATUS_WORD 读失败或被判垃圾): psok/vout_ready 保守设为 false, 不用
// vout>1 推断正常 —— 摘要故障不可知时必须保持"不确定"状态, 由 snapshotOK 拒绝判正常
// (status_raw 未标记新鲜)。上一轮判出的 summary 故障在 mergeSnapshot 的
// preserveLatchedStatus 里保留 (见 summaryFaultIDs / summaryWarnIDs)。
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
		// 真正无 detail 寄存器覆盖的摘要异常 (PMBus 规范) —— 置位时追加 fault:
		//   bit9  OTHER       (0x0200): 其它/厂商特定故障, 无 detail 寄存器
		//   bit8  UNKNOWN     (0x0100): 未知故障, 无 detail 寄存器
		//   bit12 MFR_SPECIFIC(0x1000): 厂商自定义故障, 无 detail 寄存器
		// 以下摘要位有 detail 寄存器, 由 statusBitDefs 覆盖:
		//   bit15=STATUS_VOUT / bit14=STATUS_IOUT / bit13=STATUS_INPUT / bit10=STATUS_FANS /
		//   bit7=STATUS_CML / bit2=TEMPERATURE_FAULT / bit5=VOUT_OV_FAULT (STATUS_VOUT bit7/6) /
		//   bit4=IOUT_OC_FAULT (STATUS_IOUT bit7/5) / bit3=INPUT_UV_FAULT (STATUS_INPUT bit5/4)
		// (asura 修正原错误: 旧代码把 bit5=VOUT_OV_FAULT 错当 MEMORY, 映射成 summary_memory;
		//  又把 bit12 注释成 STATUS_TEMPERATURE 完全忽略 —— 两者都已修正)
		if *sw&0x0200 != 0 {
			fault = append(fault, "summary_other")
		}
		if *sw&0x0100 != 0 {
			fault = append(fault, "summary_unknown")
		}
		if *sw&0x1000 != 0 {
			fault = append(fault, "summary_mfr")
		}
		// POWER_GOOD# 低: 电源输出未就绪, 追加到 warn 并反映到 psok=false
		if *sw&0x0800 != 0 {
			warn = append(warn, "pgood_low")
		}
		out["warn"] = warn
		out["fault"] = fault
	} else {
		// STATUS_WORD 本轮不可用 (读失败或被判垃圾):
		// 不用 vout>1 推断 psok/vout_ready=true —— 摘要故障不可知, 保守设 false,
		// 让 okFlag 和 snapshotOK 都判不正常 (见 http.go 的 okFlag/statusWordOk
		// 检查与 snapshotOK 的 status_raw 新鲜度检查)。
		// 上一轮判出的 summary 故障会在 mergeSnapshot 的 preserveLatchedStatus
		// 里保留 (遍历 summaryFaultIDs / summaryWarnIDs)。
		out["psok"] = false
		out["vout_ready"] = false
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
//
// 参数:
//   failed —— 本轮读失败的 detail 寄存器集合 (STATUS_VOUT 等原始字节为 nil)
//   swOK   —— 本轮 STATUS_WORD 是否成功读到且非垃圾 (sw != nil && !statusWordGarbage)
//
// asura 六审: summaryFaultIDs/summaryWarnIDs 保留条件 ——
//   - swOK=false (STATUS_WORD 本轮不可知) → 必须保留上一轮 summary 条目, 否则故障会被吞掉
//   - swOK=true  (STATUS_WORD 本轮已成功读到) → 不保留, 让当前 decodeStatusRegs 的结果决定。
//     之前的无条件保留会导致"上一轮 summary_other, 本轮 STATUS_WORD=0x0000" → 永远锁存 summary_other,
//     snapshotOK 永远 fault 非空 → ok=false, 直到进程重启 (asura 评论的核心 bug)。
//
//   detail 寄存器位 (statusBitDefs) 的保留逻辑不变: 只要该寄存器本轮读失败, 就保留上一轮的位 ——
//   读失败不等于"无故障", 锁存故障位不能因单次读失败被清零。
func preserveLatchedStatus(cr, pr map[string]any, failed map[string]bool, swOK bool) {
	curFault, _ := cr["fault"].([]string)
	curWarn, _ := cr["warn"].([]string)
	prevFault, _ := pr["fault"].([]string)
	prevWarn, _ := pr["warn"].([]string)
	// 1) detail 寄存器位 (statusBitDefs): 只在对应寄存器本轮读失败时保留上一轮的锁存位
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
	// 2) Summary 项 (无 detail 寄存器的摘要异常): 仅当本轮 STATUS_WORD 无效时才保留
	// swOK=true 时 decodeStatusRegs 已根据本轮 STATUS_WORD 正确生成 summary 条目;
	// 不应从上一轮继承否则清零的摘要故障 (asura 修正)
	if !swOK {
		for _, id := range summaryFaultIDs {
			if strSliceContains(prevFault, id) && !strSliceContains(curFault, id) {
				curFault = append(curFault, id)
			}
		}
		for _, id := range summaryWarnIDs {
			if strSliceContains(prevWarn, id) && !strSliceContains(curWarn, id) {
				curWarn = append(curWarn, id)
			}
		}
	}
	cr["fault"] = curFault
	cr["warn"] = curWarn
}
