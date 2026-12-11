package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"fnos-powerguard/internal/crpsump"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("psu-monitor-go", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1", "")
	port := fs.Int("port", 3878, "")
	sockPath := fs.String("socket", "", "")
	webRoot := fs.String("web-root", "ui/static", "")
	pidFile := fs.String("pid", "", "")
	_ = fs.String("log", "", "") // 兼容 Python 参数, 日志固定写 LogPath
	cfgPath := fs.String("config", "", "")
	energyPath := fs.String("energy", "", "") // 耗电统计文件, 默认与 --config 同目录 energy.json
	_ = fs.Parse(args)

	if *pidFile != "" {
		_ = os.WriteFile(*pidFile, []byte(strconv.Itoa(os.Getpid())), 0644)
	}

	// 读取 GPIO 引脚配置 (scl_pin / sda_pin / alert_pin), 缺省用默认
	sclPin, sdaPin := crpsump.DefaultSCL, crpsump.DefaultSDA
	alertPin := ""
	configured := false
	if *cfgPath != "" {
		if data, err := os.ReadFile(*cfgPath); err == nil {
			var cfg struct {
				Scl   string `json:"scl_pin"`
				Sda   string `json:"sda_pin"`
				Alert string `json:"alert_pin"`
			}
			if json.Unmarshal(data, &cfg) == nil {
				if cfg.Scl != "" {
					sclPin = cfg.Scl
				}
				if cfg.Sda != "" {
					sdaPin = cfg.Sda
				}
				alertPin = cfg.Alert
				// 仅完整引脚对才算已配置 (与宿主 backend/powerguard/main.go 对齐):
				// 空文件 {} 或缺字段不得在启动时触发 GPIO 方向初始化
				configured = cfg.Scl != "" && cfg.Sda != ""
			}
		} else {
			crpsump.Logf("警告: 读取 GPIO 配置失败 (%s): %v", *cfgPath, err)
		}
	}

	bus := crpsump.NewBus(sclPin, sdaPin, configured)
	// SMBALERT# 监测针脚 (可选, 与宿主对齐): 与 SCL/SDA 冲突时 SetAlertPin 会拒绝
	if alertPin != "" {
		if ok, msg := bus.SetAlertPin(alertPin); !ok {
			crpsump.Logf("警告: alert_pin %s 不可用: %s", alertPin, msg)
		}
	}
	srv := &crpsump.AppServer{Bus: bus, WebRoot: *webRoot, ConfigPath: *cfgPath}

	// 耗电统计文件路径: --energy > 与 config 同目录 > 当前目录
	ep := *energyPath
	if ep == "" && *cfgPath != "" {
		ep = filepath.Join(filepath.Dir(*cfgPath), "energy.json")
	}
	if ep == "" {
		ep = "energy.json"
	}
	// 生命周期 ctx: 独立入口与内嵌入口 (backend/powerguard) 使用同一套生命周期 ——
	// 传给两个后台任务及 AppServer.LifecycleCtx, 退出时先取消、等采样结束, 再保存最终统计。
	ctx, cancel := context.WithCancel(context.Background())
	srv.LifecycleCtx = ctx
	energy, energyStop := crpsump.StartEnergy(bus, ep, ctx)
	// SMBALERT# 监测必须在 StartStatusRefresher 之前启动: 刷新 goroutine 一启动就会
	// readAll → attachAlert → 读 alertMon, 如果 alertMon 还没初始化完, 首帧快照会
	// transiently alert.enabled=false (asura 审计指出的数据竞争 / happens-before 缺失)。
	historyPath := filepath.Join(filepath.Dir(ep), "alerts.json")
	crpsump.StartAlerts(bus, historyPath)
	crpsump.StartStatusRefresher(bus, ctx) // 状态快照后台刷新: 页面首开即有数据

	// 启动自检: 仅在 GPIO 已配置后才读取电源
	crpsump.LogStartup(bus, sclPin, sdaPin)

	var ln net.Listener
	var err error
	if *sockPath != "" {
		// 飞牛网关模式: 监听 Unix domain socket, 由 fnOS 网关反代。
		// 权限 0750(owner+group 可连): 不开放到 0777, 避免任意本地进程绕过网关直连控制风扇。
		// 独立部署时依赖 fnOS 网关鉴权; 若网关以不同用户/组运行导致连不上, 按需放宽。
		_ = os.Remove(*sockPath)
		if d := filepath.Dir(*sockPath); d != "" {
			_ = os.MkdirAll(d, 0755)
		}
		ln, err = net.Listen("unix", *sockPath)
		if err == nil {
			// 0660: pathname socket 的 accept 连接需要 write 权限, 同组 gateway 才能 connect
			if errChmod := os.Chmod(*sockPath, 0660); errChmod != nil {
				crpsump.Logf("unix socket chmod 0660 失败 (权限/容器): %v — 普通用户 connect 可能受限", errChmod)
			}
			crpsump.Logf("listening on unix socket %s (0660)", *sockPath)
		}
	} else {
		ln, err = net.Listen("tcp", fmt.Sprintf("%s:%d", *addr, *port))
	}
	if err != nil {
		crpsump.Logf("监听失败: %v", err)
		os.Exit(1)
	}

	hs := &http.Server{Handler: srv}
	go func() {
		if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
			crpsump.Logf("服务异常: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	cancel()     // 先取消 ctx: 停止后台刷新与耗电采样
	energyStop() // 等采样协程退出, 避免正在写统计时落盘
	energy.Save()
	_ = hs.Close()
}
