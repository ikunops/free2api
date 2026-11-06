//go:build windows

// main_windows.go free2api 桌面控制台（WebView2）。
//
// 为什么是「同进程 + 反向代理」而不是「另起一个 free2api.exe 子进程」：
//  1. 启停开关就在这个窗口里，同进程调 gateway.Start/Stop 最直接：不用猜子进程
//     PID，也不会碰上「PID 文件是陈旧的」这类问题。
//  2. 管理页由桌面程序自己内嵌提供（internal/webui），所以**网关停着的时候窗口照样
//     能开**——用户才能在那个页面上把网关再打开。页面里的相对请求全部反向代理到
//     网关端口；网关没跑就回 503，页面显示「已停止」。
//  3. 端口上已经有 free2api 在跑时（例如网关作为计划任务常驻），探测到就直接代理
//     过去，窗口退化成纯控制台，而不是报错白屏。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	webview "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"

	"free2api/internal/gateway"
	"free2api/internal/webui"
)

// iconResourceID cmd/desktop/rsrc_windows_*.syso 里「图标组」（RT_GROUP_ICON）的资源号。
//
// 为什么不是 1：同一个 .syso 里还嵌了应用清单（RT_MANIFEST，ID 固定为 1），rsrc 给
// 图标组分配的是下一个可用号，实测是 2。写死成 1 的话 LoadImageW 返回 0，窗口拿到
// HICON=NULL，任务栏与标题栏就没有图标（已踩过）。desktop_test.go 的
// TestIconResourceMatchesConstant 会枚举真实资源号盯着这个常量：哪天 rsrc 换了分配
// 策略，测试先炸，而不是悄悄退化成没图标。
const iconResourceID = 2

// desktop 桌面控制台的全部可变状态。
//
// 锁只保护字段读写；Start/Stop 这类慢动作都在锁外做（见 startGateway / stopGateway），
// 否则一次停机就能把 /__desktop/state 这个高频轮询端点卡住。
type desktop struct {
	mu      sync.Mutex
	cfgPath string
	// deployDir 是「运行态归属目录」：config.json / auths / data 都相对它解析。
	// 默认等于 config.json 所在目录；如果 exe 被单独放进一个新文件夹，
	// discoverDeployDir 会选回本机已有部署，而不是就地在空目录里新建一套。
	//
	// 为什么不能继续只认 exeDir：升级时用户常常只把新 exe 解压到新目录再双击。
	// 那样 ensureConfig 会就地生成空配置，网关随后按 ./auths 读空目录，
	// 表现就是「一升级账号全没了」。账号其实还在旧目录，只是程序看错了地方。
	deployDir string
	exeDir    string

	inst     *gateway.Instance
	starting bool
	lastErr  string
	// lease 是「谁控制这个端口」的互斥体句柄（见 acquirePortLease）。网关在跑时
	// 一直握着；停止、启动失败、进程退出都会释放。端口上的排他性靠它，
	// 不靠「谁先 bind 上」。
	lease windows.Handle

	gwAddr string // config.json 的 listen，例如 127.0.0.1:7864
	proxy  *httputil.ReverseProxy

	probeAt time.Time // 上次探测「外部是否已有 free2api」的时间
	probeOK bool

	// floatWin 桌面悬浮窗。指针常驻：它的生命周期独立于主控制台窗口
	//（关掉控制台不关浮窗，只随进程退出），所以必须在 desktop 上有个稳定地址。
	floatWin *floatWin
}

func main() {
	cfgFlag := flag.String("config", "", "config.json 路径（默认取 exe 同目录）")
	headless := flag.Bool("headless", false, "只起控制服务、不开窗口（自检/无人值守用）")
	ctrlPort := flag.Int("ctrl", 0, "控制服务端口（0 = 随机空闲端口）")
	flag.Parse()

	exe, err := os.Executable()
	if err != nil {
		fatal("找不到自身路径: " + err.Error())
	}
	exeDir := filepath.Dir(exe)

	cfgPath := *cfgFlag
	var deployDir string
	if cfgPath == "" {
		// 没显式 -config 时，先找回本机已有部署，再退回 exe 同目录。
		// 必须在 ensureConfig 之前做：一旦在新目录写出空配置，
		// 之后就再也分不清「这是新部署」还是「升级时放错了位置」。
		deployDir = discoverDeployDir(exeDir)
		cfgPath = filepath.Join(deployDir, "config.json")
	}
	if abs, aerr := filepath.Abs(cfgPath); aerr == nil {
		cfgPath = abs
	}
	if deployDir == "" {
		deployDir = filepath.Dir(cfgPath)
	}
	log.Printf("部署目录: %s（exe: %s）", deployDir, exeDir)
	// 记下「这次用的就是这里」：下次无论 exe 被解压到哪个目录，都能靠这份
	// 指针回到同一份账号/状态，而不是在空目录里重新开始。
	writeDeployPointer(deployDir)
	// 工作目录跟着 config.json 走：config 里的 auth_dir / state_file 都是相对路径，
	// 「exe + config.json + auths/ + data/ 放一个文件夹」整体迁移才成立。
	if werr := os.Chdir(filepath.Dir(cfgPath)); werr != nil {
		log.Printf("WARN: chdir %s: %v", filepath.Dir(cfgPath), werr)
	}

	setupLogging(deployDir)
	// 网络自检只用于写日志，绝不能挡在窗口创建之前：开启 VPN/TUN 时
	// net.LookupHost 可能等到系统 DNS 超时，表现为「exe 点了半天不开」。
	// 放到后台并让自检自身带预算，窗口/本地 WebView 控制台不依赖外网。
	go logNetSelfCheck()

	// 第一次运行还没有 config.json：生成一份最小可用的，而不是让窗口里只显示一条
	// 「load config: ... no such file」。生成的内容全部可以在「输出 API」页里改。
	if err := ensureConfig(cfgPath); err != nil {
		log.Printf("WARN: 生成默认配置失败: %v", err)
	}

	d := &desktop{cfgPath: cfgPath, deployDir: deployDir, exeDir: exeDir}
	d.gwAddr = resolveListen(cfgPath)
	d.proxy = newProxy(d.gwAddr)

	// 桌面程序就是网关的唯一宿主：开窗即接管。startGateway 会先撤掉看门狗暂停、
	// 把别的 free2api 进程清掉，再在自己进程里绑端口——不再有「端口上已有网关，
	// 本窗口只当控制台」那种两个进程对着同一端口、各自显示一套状态的情形。
	// 明明端口被占却没起来，也照旧把窗口打开：错误显示在概览页，用户能手动重试。
	if err := d.startGateway(); err != nil {
		log.Printf("首次启动网关失败（窗口照常打开，可在概览页重试）: %v", err)
	}

	d.floatWin = newFloatWin(filepath.Join(deployDir, "data", "floatwin.json"), d.gwAddr, "")
	floatOwner = d.floatWin
	go d.syncFloatGateway()

	// 之前开着悬浮窗就把它恢复回来。缺这一步的表现是：设置页开关显示「已开启」，
	// 但重启桌面程序后小窗不见了 —— 因为 enabled 只在用户点开关（floatApply）时
	// 被读，从来没在启动路径上被读。配置里写着开，程序却当它关着。
	if d.floatWin.wantsWindow() {
		// 等网关真正能应答再做首连，然后挂一个自愈循环。
		//
		// 为什么不能只 sleep 1200ms 拉倒：踩过两回 ——
		//  1. 另一实例正在退、SSE 端点还没起来，首连没拿到数据；
		//  2. 建窗线程偶发 5s 超时（认领 UI 消息队列的那一下），f.hwnd 已置位、
		//     窗口其实在跑，但调用方已经放弃，之后没人再管它，一直显示「网关未连接」。
		// 现在的语义：start 失败就重试（幂等，hwnd!=0 早退），连上且收到数据后
		// 每 5s 复查一次 /healthz；断供超过 20s（网关重启/地址变了）就重连，
		// 用 d.gwAddr 现读，不捕旧地址。
		go ensureFloatLoop(d)
	}

	ctrlAddr, err := serve(d, *ctrlPort)
	if err != nil {
		fatal("控制服务起不来: " + err.Error())
	}
	log.Printf("桌面控制台控制服务: http://%s/  （网关 %s）", ctrlAddr, d.gwAddr)

	uiURL := desktopUIURL(ctrlAddr)

	if *headless {
		log.Printf("headless 模式：浏览器打开 %s 即可操作；Ctrl+C 退出", uiURL)
		waitSignal()
		d.stopFloat()
		// 工具模式：只收自己那份，不按全局开关、不动看门狗——headless 常用于
		// 临时自检，替用户写 pause 会让真正的看门狗从此不再工作。
		d.stopHostedGateway()
		return
	}

	winW, winH := defaultWindowSize()
	dpi := systemDPI()
	// defaultWindowSize 给的是 DIP，这里换回物理像素再交给 WebView2：
	// CreateWindowExW 与 WM_GETMINMAXINFO 全程按物理像素对话，直接塞 DIP 会在
	// 高 DPI 屏上把窗口建成「物理 1280 = CSS 1024」的窄窗。
	pxW, pxH := dipToPx(winW, dpi), dipToPx(winH, dpi)
	// WebView2 是独立浏览器进程，不继承 Go 的 loopbackTransport。机器开着
	// 系统代理/VPN 时，它可能把 127.0.0.1 也交给代理，表现为控制服务明明在
	// 监听，窗口却一直停在 ERR_CONNECTION_TIMED_OUT。控制台只访问本机控制
	// 服务，不需要任何外部网络，所以强制 WebView2 直连，避免代理层插手。
	forceWebViewDirect()
	w := webview.NewWithOptions(webview.WebViewOptions{
		AutoFocus: true,
		DataPath:  filepath.Join(deployDir, "data", "webview2"),
		WindowOptions: webview.WindowOptions{
			Title: "Free2API · 网关控制台",
			// 窗口与任务栏用嵌入的图标组；不传的话是系统默认图标。
			IconId: iconResourceID,
			// 默认尺寸按主屏工作区算（defaultWindowSize），不再写死 1280x860：
			// 那在 2K 屏上只占一半宽，首屏 KPI 还会掉到 3 列。
			Width:  uint(pxW),
			Height: uint(pxH),
			Center: true,
		},
	})
	if w == nil {
		fatal("WebView2 初始化失败。请确认已安装 Microsoft Edge WebView2 Runtime。\n" +
			"临时替代：用 -headless 参数启动，然后浏览器打开控制台地址。")
	}
	defer w.Destroy()
	// 最小尺寸 960x640（DIP 口径：再小布局就散了）同样要换回物理像素，
	// 否则高 DPI 屏上这个下限会被系统当作物理像素，实际只允许缩到 CSS 640 宽。
	// 但下限不能超过当前窗口（= 工作区）：小屏高缩放下「960 DIP」可能比整块工作区
	// 还大，那样一拖拽窗口就被撑到屏幕外，标题栏都点不到。上限夹在工作区里，
	// 小屏上退化成「只能放大不能缩小」，总好过窗口大到没法操作。
	minPxW, minPxH := dipToPx(960, dpi), dipToPx(640, dpi)
	if minPxW > pxW {
		minPxW = pxW
	}
	if minPxH > pxH {
		minPxH = pxH
	}
	w.SetSize(minPxW, minPxH, webview.HintMin)
	// 库自带的 Center 按整个屏幕居中，会压到任务栏；这里按工作区再摆一次。
	centerWindowInWorkArea(uintptr(w.Window()), pxW, pxH)
	w.Navigate(uiURL)
	w.Run() // 阻塞到窗口关闭

	d.stopFloat()
	// 关窗口 = 完全退出：网关、别的残留进程、看门狗一起收掉（stopGateway 的全局语义），
	// 然后进程自己退出。留一个「窗口没了但网关还在跑、还被看门狗按分钟拉回来」的
	// 尾巴，正是以前端口上总有多份实例、状态各说各的根因。
	done := make(chan struct{})
	go func() {
		_ = d.stopGateway()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		// 兜底：停机路径被某个后台任务卡住时，窗口已经关了、进程却还占着端口，
		// 下一次启动就会 bind 失败。这里直接结束进程，由系统回收全部 socket。
		log.Printf("退出清理超过 8s 未完成，强制结束进程（端口由系统回收）")
		os.Exit(0)
	}
	log.Printf("窗口已关闭，退出")
}

// ensureFloatLoop 悬浮窗启动 + 自愈：首连失败就重试，数据断供就重连，
// 网关重启换了地址也跟得上（每次都现读 d.gwAddr）。进程退出由 stopChan 收尾。
func ensureFloatLoop(d *desktop) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	lastFail := ""
	for {
		f := d.floatWin
		if f == nil || !f.wantsWindow() {
			return // 用户把它关了；再开走 applyFloat，不用这个循环重新拉起
		}
		if !f.running() {
			if err := f.start(); err != nil {
				if msg := err.Error(); msg != lastFail {
					lastFail = msg
					log.Printf("按上次的设置恢复悬浮窗失败（重试中）: %v", err)
				}
			} else {
				lastFail = ""
			}
		}
		// 地址/密钥每条循环都同步一次；setGateway 内部只在真的变了时才断流。
		d.syncFloatGateway()
		if _, readAt, ok := f.snapState(); ok {
			// 连接悬死判定：SSE 每 20s 至少一个心跳字节，40s 没读到任何字节
			// 说明这条连接已经没人喂了（网关重启/网络切换），主动断开重连。
			if !readAt.IsZero() && time.Since(readAt) > 40*time.Second {
				log.Printf("悬浮窗数据源 40s 无字节，主动重连")
				f.dropGateway()
			}
		}
		// 网关停了就断开，别把「旧地址的残连」当还连着；网关回来后
		// streamLoop 的重连会立即接上。
		if !d.externalAlive(d.gwAddr) {
			f.dropGateway()
		}
		select {
		case <-f.stopChan():
			return
		case <-t.C:
		}
	}
}

// ---------------------------------------------------------------- 网关启停

func (d *desktop) startGateway() error {
	d.mu.Lock()
	// 托管实例可能已经自己退了：另一个窗口/外部工具点了「停止网关」（走
	// /admin/shutdown）、监听期致命错误、或调度侧的停机。这时 d.inst 仍非 nil，
	// 老代码直接 return nil —— 开关从此「点一次成功一次、就是不启动」，页面永远
	// 停在上次的状态。所以先确认实例还活着，死了就清掉再走正常启动路径。
	var dead *gateway.Instance
	var staleLease windows.Handle
	if d.inst != nil {
		select {
		case <-d.inst.Done():
			dead = d.inst
			d.inst = nil
			// 实例死了，租约也必须一起放掉：否则下一次 startGateway 会撞上
			// 「控制权还在另一个程序手里」——而那个「另一个」就是它自己。
			staleLease = d.lease
			d.lease = 0
		default:
			d.mu.Unlock()
			return nil
		}
	}
	if d.starting {
		d.mu.Unlock()
		return errors.New("网关正在启动中，请稍候")
	}
	d.starting = true
	cfgPath := d.cfgPath
	d.mu.Unlock()

	// 已经退出的实例只剩 cleanups 没跑（Flush / 关 DB）。Stop 幂等，锁外补一刀。
	if dead != nil {
		dead.Stop()
	}
	releasePortLease(staleLease)

	defer func() {
		d.mu.Lock()
		d.starting = false
		d.mu.Unlock()
	}()

	// 端口号自己读一遍（宽松解析），真正的配置校验交给 gateway.Start：
	// 这样「配置写坏了」报的是网关原话，桌面程序不重复实现一套校验规则。
	listen := resolveListen(cfgPath)

	// 单实例接管：先撤掉上一次「停止」留下的看门狗暂停，再抢端口控制权。
	// 顺序很重要——先有租约再清场再绑定，两次同时启动也不会互相踩（没有租约
	// 时，两个进程会各自杀掉对方然后抢同一个端口，最后留下一个半死的控制台）。
	if err := setKeepalivePaused(d.deployDir, false); err != nil {
		log.Printf("WARN: 撤掉 keepalive.pause 失败: %v", err)
	}

	lease, held, lerr := acquirePortLease(listen)
	if lerr != nil {
		d.setErr(lerr)
		return lerr
	}
	if held {
		// 控制权在别人手里：先把这个端口上的免费网关请走，再重抢。
		d.reclaimOn(listen)
		for i := 0; i < 15; i++ {
			time.Sleep(200 * time.Millisecond)
			lease, held, lerr = acquirePortLease(listen)
			if lerr != nil {
				d.setErr(lerr)
				return lerr
			}
			if !held {
				break
			}
			if i == 6 {
				// 兜底：持有者没在监听（残壳 / 只握租约 / 正在退出），
				// pidListeningOn 拿不到它，reclaimOn 的端口分支就无从下手。
				// 这时按「所有 free2api 进程」再扫一轮。
				log.Printf("端口 %s 租约仍被持有但无监听者，按进程名兜底清场", listen)
				d.reclaimAllFree2API()
			}
		}
		if held {
			err := fmt.Errorf("端口 %s 的控制权仍在另一个程序手里（不是本目录的 free2api，已拒绝接管）", listen)
			d.setErr(err)
			return err
		}
	}
	holdPortLease(lease)
	kept := false
	defer func() {
		if !kept {
			releasePortLease(lease)
		}
	}()

	// 清场：同目录里别的 free2api（旧版没退干净、另一个窗口自带的实例）一并收掉。
	d.reclaimOn(listen)

	// 端口上如果坐着别家的程序，别硬绑：报清楚是谁。否则用户只看到
	// 「bind: Only one usage」，完全不知道该关哪个。
	if pid, _ := pidListeningOn(listen); pid != 0 && !probeFree2API(listen) {
		err := fmt.Errorf("端口 %s 已被 %s 占用，它不是 free2api，本程序不接管；请先关掉它，或改配置里的 listen",
			listen, portOwnerHint(listen))
		d.setErr(err)
		return err
	}

	inst, err := gateway.Start(gateway.Options{ConfigPath: cfgPath})
	if err != nil {
		d.setErr(err)
		return err
	}

	// 绑定 socket 在 Start 的后台 goroutine 里做，所以「端口被占」不会让 Start 返回错误。
	// 等一拍再确认：真失败了就当成启动失败报出去，而不是留个假运行态。
	select {
	case <-inst.Done():
		if lerr := inst.Err(); lerr != nil {
			inst.Stop()
			d.setErr(lerr)
			return lerr
		}
	case <-time.After(700 * time.Millisecond):
	}

	d.mu.Lock()
	d.inst = inst
	d.lease = lease
	d.gwAddr = listen
	d.proxy = newProxy(listen)
	d.lastErr = ""
	d.probeOK = false
	d.probeAt = time.Time{}
	d.mu.Unlock()
	kept = true // 租约交棒给 d.lease，由 stopGateway 释放
	log.Printf("网关已启动，监听 %s（已持有端口控制权）", listen)
	// 清场时被杀掉的旧窗口如果正好走到退出流程，它可能把 pause 又写回来；
	// 这里补一刀，保证「网关照常跑」和「看门狗别插手」两个信号一致。
	if err := setKeepalivePaused(d.deployDir, false); err != nil {
		log.Printf("WARN: 删除 keepalive.pause 失败: %v", err)
	}
	d.syncFloatGateway()
	return nil
}

// stopHostedGateway 只停本窗口托管的实例，绝不去动端口上别人的进程。
// 只给 headless（自检 / 无人值守）的退出路径用 —— 那是工具模式，不该替用户
// 按全局开关。窗口关闭与页面里的「停止网关」都走 stopGateway。
func (d *desktop) stopHostedGateway() {
	d.mu.Lock()
	inst := d.inst
	lease := d.lease
	d.inst = nil
	d.lease = 0
	d.mu.Unlock()
	if inst != nil {
		inst.Stop()
		log.Printf("网关已停止（本窗口托管）")
	}
	releasePortLease(lease)
}

// stopGateway 全局关闭：托管实例、端口上的外部进程、以及任何残留的 free2api
// 进程一起收掉，最后写下 keepalive.pause 让看门狗收手。
//
// 「全局」是刻意的：以前只关自己那份，剩下的进程仍然在应答端口，页面上的状态、
// 账号数、报错就各说各的；用户点一次「停止」，过一分钟又被看门狗拉起来。
// 现在关就是真关——不再有第二个 free2api 活在后台，也不会有谁悄悄把它开回来。
func (d *desktop) stopGateway() error {
	d.mu.Lock()
	inst := d.inst
	addr := d.gwAddr
	d.inst = nil
	d.mu.Unlock()

	// 停完必须让「外部进程」探测缓存失效。托管分支原来直接 return，缓存里还留着
	// 上一轮为 true 的结果（悬浮窗循环 5s 一次、state 3s 缓存），于是 stop 接口的
	// 响应体自己就带着 external:true —— 页面据此把「已停止」画成「运行中（外部进程）」，
	// 按钮还是「停止网关」，用户再点一次只得到「网关本来就没在跑」。
	defer func() {
		d.mu.Lock()
		d.probeAt = time.Time{}
		d.probeOK = false
		d.mu.Unlock()
	}()

	if inst != nil {
		inst.Stop()
		log.Printf("网关已停止（本窗口托管）")
	}
	// 没有托管实例也别急着走：端口上那个网关可能是别的进程（计划任务 / 另一个
	// 窗口 / 旧版残留），既然用户点的是「停止网关」，就得把它一起关掉。
	if probeFree2API(addr) {
		if err := stopExternalGateway(addr); err != nil {
			d.setErr(err)
			log.Printf("停止外部网关失败: %v", err)
			return err
		}
		log.Printf("网关已停止（外部进程）")
	}

	// 清场：没绑端口的残壳（旧版、另一个窗口自带的实例）也一并收掉。
	killed, failed := killGatewayProcesses(os.Getpid(), d.deployDir)
	if len(killed) > 0 {
		log.Printf("已清掉其它网关进程：%v", killed)
	}
	if len(failed) > 0 {
		log.Printf("WARN: 仍有网关进程没退出：%v", failed)
	}

	// 最后才按暂停键：顺序反过来的话，看门狗可能在「已经杀掉、还没写 pause」
	// 的这一秒里把网关重新拉起来。
	if err := setKeepalivePaused(d.deployDir, true); err != nil {
		log.Printf("WARN: 写 keepalive.pause 失败: %v", err)
	}

	// 交还端口控制权。放在最后：清理期间仍然握着租约，别家程序没法趁这个窗口
	// 挤进来抢 7864。
	d.mu.Lock()
	lease := d.lease
	d.lease = 0
	d.mu.Unlock()
	releasePortLease(lease)

	d.setErr(nil)
	log.Printf("网关已全局关闭（看门狗已暂停，端口控制权已释放）")
	return nil
}

func (d *desktop) setErr(err error) {
	d.mu.Lock()
	if err != nil {
		d.lastErr = err.Error()
	} else {
		d.lastErr = ""
	}
	d.mu.Unlock()
}

// ---------------------------------------------------------------- 状态

type stateView struct {
	Desktop    bool   `json:"desktop"`
	Running    bool   `json:"running"`
	External   bool   `json:"external"`
	Starting   bool   `json:"starting"`
	Listen     string `json:"listen"`
	Base       string `json:"base"`
	ConfigPath string `json:"config_path"`
	Error      string `json:"error,omitempty"`
}

func (d *desktop) state() stateView {
	d.mu.Lock()
	inst := d.inst
	starting := d.starting
	lastErr := d.lastErr
	gwAddr := d.gwAddr
	cfgPath := d.cfgPath
	d.mu.Unlock()

	running := false
	if inst != nil {
		select {
		case <-inst.Done():
			if e := inst.Err(); e != nil && lastErr == "" {
				lastErr = e.Error()
			}
		default:
			running = true
		}
	}

	external := false
	if !running && !starting {
		external = d.externalAlive(gwAddr)
	}
	if external && lastErr != "" {
		// 端口上有个能应答的 free2api：之前那条 bind 失败（或别的启动错误）已经不代表现状，
		// 挂在页面上只会误导。真正需要看的错误会在下次启动失败时重新写进来。
		lastErr = ""
	}

	return stateView{
		Desktop:    true,
		Running:    running,
		External:   external,
		Starting:   starting,
		Listen:     gwAddr,
		Base:       baseURL(gwAddr),
		ConfigPath: cfgPath,
		Error:      lastErr,
	}
}

// -------------------------------------------------- 悬浮窗
//
// 浮窗的三个端点与生命周期都挂在控制服务上，不经过网关：这样「网关停着的时候
// 也能把浮窗关掉」——否则一个指向死端口的浮窗用户就只能杀进程。

func (d *desktop) floatView() map[string]any {
	d.mu.Lock()
	f := d.floatWin
	d.mu.Unlock()
	if f == nil {
		return map[string]any{"available": false, "enabled": false, "running": false}
	}
	return f.view()
}

func (d *desktop) applyFloat(req floatApply) error {
	d.mu.Lock()
	f := d.floatWin
	d.mu.Unlock()
	if f == nil {
		return errors.New("当前构建未带悬浮窗（仅 Windows 桌面程序支持）")
	}
	return f.apply(req)
}

func (d *desktop) stopFloat() {
	d.mu.Lock()
	f := d.floatWin
	d.mu.Unlock()
	if f != nil {
		f.closeWin()
	}
}

// syncFloatGateway 把网关地址/密钥同步给浮窗的数据源。
// 启停网关后 listen 可能变（配置里改过端口），不跟着走的话浮窗会一直连旧地址。
func (d *desktop) syncFloatGateway() {
	d.mu.Lock()
	f := d.floatWin
	addr := d.gwAddr
	inst := d.inst
	d.mu.Unlock()
	if f == nil {
		return
	}
	_ = inst
	// api_key 直接从 config.json 读（宽松解析）：Instance 不暴露配置，
	// 而浮窗只需要这一串用来拼 SSE 的 ?api_key=。
	f.setGateway(addr, resolveAPIKey(d.cfgPath))
}

// externalAlive 端口上是否已经有一个 free2api 在应答。3 秒缓存：状态端点是页面
// 轮询的高频入口，不能每次请求都往外打一次 TCP。
func (d *desktop) externalAlive(addr string) bool {
	d.mu.Lock()
	if !d.probeAt.IsZero() && time.Since(d.probeAt) < 3*time.Second {
		ok := d.probeOK
		d.mu.Unlock()
		return ok
	}
	d.mu.Unlock()

	ok := probeFree2API(addr)

	d.mu.Lock()
	d.probeAt = time.Now()
	d.probeOK = ok
	d.mu.Unlock()
	return ok
}

func probeFree2API(addr string) bool {
	client := &http.Client{Timeout: 900 * time.Millisecond, Transport: loopbackTransport}
	resp, err := client.Get(baseURL(addr) + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	// 认服务名：端口上可能是别的程序，不能因为「有人应答」就当成网关。
	var body struct {
		Service string `json:"service"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	return body.Service == "free2api"
}

// ---------------------------------------------------------------- HTTP 控制面

func serve(d *desktop, port int) (string, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__desktop/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, d.state())
	})
	mux.HandleFunc("POST /__desktop/gateway/start", func(w http.ResponseWriter, r *http.Request) {
		if err := d.startGateway(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok": false, "error": map[string]string{"message": err.Error()},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": d.state()})
	})
	mux.HandleFunc("POST /__desktop/gateway/stop", func(w http.ResponseWriter, r *http.Request) {
		if err := d.stopGateway(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok": false, "error": map[string]string{"message": err.Error()},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": d.state()})
	})
	// 悬浮窗：走控制服务而不是网关，所以网关停着也能开关/改配置。
	mux.HandleFunc("GET /__desktop/floatwin", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, d.floatView())
	})
	mux.HandleFunc("POST /__desktop/floatwin", func(w http.ResponseWriter, r *http.Request) {
		var req floatApply
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": map[string]string{"message": "请求体解析失败: " + err.Error()},
			})
			return
		}
		if err := d.applyFloat(req); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok": false, "error": map[string]string{"message": err.Error()},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": d.floatView()})
	})
	// 管理页由桌面程序自己发：网关停着时这个页面也必须能打开。
	mux.HandleFunc("GET /{$}", d.page)
	mux.HandleFunc("GET /management.html", d.page)
	// 其余一律转给网关。
	mux.HandleFunc("/", d.serveProxy)

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 20 * time.Second}
	go func() {
		if serr := srv.Serve(ln); serr != nil && serr != http.ErrServerClosed {
			log.Printf("控制服务退出: %v", serr)
		}
	}()
	return ln.Addr().String(), nil
}

// desktopUIURL 是 WebView2 加载内嵌管理页的地址。它只指向本机控制服务，
// 页面资源由 free2api 自己提供，不依赖互联网。
func desktopUIURL(ctrlAddr string) string {
	return "http://" + ctrlAddr + "/management.html"
}

// webViewDirectArgs 给 WebView2 强制直连。WebView2 和 Go 进程不是同一套
// 网络栈：Go 侧可以给 loopbackTransport 设 Proxy=nil，但 WebView2 仍会读取
// Windows 系统代理 / VPN 的 PAC。用户开了代理时，控制台的 127.0.0.1 请求
// 被代理截走，就会出现「服务明明在监听，窗口却 ERR_CONNECTION_TIMED_OUT」。
// 这里仅对桌面 UI 的浏览器进程生效，不影响网关访问上游。
func webViewDirectArgs(existing string) string {
	const direct = "--proxy-server=direct:// --proxy-bypass-list=*"
	existing = strings.TrimSpace(existing)
	if strings.Contains(existing, "--proxy-server=direct://") {
		return existing
	}
	if existing == "" {
		return direct
	}
	return existing + " " + direct
}

func forceWebViewDirect() {
	const key = "WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"
	_ = os.Setenv(key, webViewDirectArgs(os.Getenv(key)))
}

// page 发内嵌的管理页，并在 <head> 里塞一个「真实网关地址」。
// 页面的 Base URL 显示必须指向网关端口，而不是这个随机的控制端口。
func (d *desktop) page(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	base := baseURL(d.gwAddr)
	d.mu.Unlock()

	html := string(webui.Page())
	inject := "<script>window.__F2A_BASE__=" + jsString(base) + ";window.__F2A_DESKTOP__=true;</script>"
	if strings.Contains(html, "<head>") {
		html = strings.Replace(html, "<head>", "<head>\n"+inject, 1)
	} else {
		html = inject + html
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, html)
}

func (d *desktop) serveProxy(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	inst := d.inst
	proxy := d.proxy
	gwAddr := d.gwAddr
	d.mu.Unlock()

	running := false
	if inst != nil {
		select {
		case <-inst.Done():
		default:
			running = true
		}
	}
	if !running {
		running = d.externalAlive(gwAddr)
	}
	if !running || proxy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": map[string]string{"message": "网关未启动：在「概览」页点「启动网关」。"},
		})
		return
	}
	proxy.ServeHTTP(w, r)
}

func newProxy(addr string) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: hostPort(addr)}
	p := httputil.NewSingleHostReverseProxy(target)
	// FlushInterval=-1：每个写入立即冲刷，否则 SSE 会被 bufio 攒住，流式输出看起来卡住。
	p.FlushInterval = -1
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		msg, _ := json.Marshal("连不上网关：" + err.Error())
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%s}}`, msg)
	}
	return p
}

// ---------------------------------------------------------------- 小工具

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// baseURL 把 listen 形态（":7863" / "127.0.0.1:7863"）翻成可点的 URL。
// loopbackTransport 只用于「必须打到 127.0.0.1」的请求（健康探测、优雅停机、悬浮窗 SSE）。
//
// 显式 Proxy: nil 而不是用零值 Client：零值 Client 走 http.DefaultTransport，而它
// 会读 HTTP(S)_PROXY / 系统代理。Go 对 loopback 目标有豁免，但那是「环境代理」这
// 一路才有的规则；一旦机器上开着 VPN 客户端（系统代理指向某个本地端口、或 TUN
// 把 DNS/路由改了一半），这层豁免就成了要赌的东西。探测/停机/SSE 不能赌——
// 它们失败的表现就是「网关明明在跑，界面说已停止」「浮窗一直未连接」。
var loopbackTransport = &http.Transport{Proxy: nil}

func baseURL(addr string) string { return "http://" + hostPort(addr) }

func hostPort(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return defaultListen
	}
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		if strings.Trim(strings.TrimSpace(addr[:i]), "[]") == "" {
			return "127.0.0.1" + addr[i:]
		}
		return addr
	}
	// 只写了端口（"7863"）：补回环主机。
	return "127.0.0.1:" + addr
}

// resolveListen 只为「还没启动网关」时也能显示地址：配置读不动就回落默认端口。
// 这里刻意不用 gateway.Load：它要连带做归一化校验，而此刻我们只是想知道端口号，
// 配置哪怕有一处非法也不该让窗口连地址都显示不出来（真正的报错留给 Start）。
// resolveAPIKey 宽松读 config.json 的 api_key，读不到就当没配。
func resolveAPIKey(cfgPath string) string {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	var probe struct {
		APIKey string `json:"api_key"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return ""
	}
	return strings.TrimSpace(probe.APIKey)
}

func resolveListen(cfgPath string) string {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return defaultListen
	}
	var probe struct {
		Listen string `json:"listen"`
	}
	if json.Unmarshal(raw, &probe) != nil || strings.TrimSpace(probe.Listen) == "" {
		return defaultListen
	}
	return probe.Listen
}

const defaultListen = "127.0.0.1:7863"

// defaultConfig 首次运行生成的最小配置。
//
// listen 固定回环：config 里 admin.enabled=true 且 api_key 为空时，网关只允许
// 监听纯回环地址（见 gateway.listenIsLoopbackOnly）。写 "127.0.0.1:7863" 而不是
// ":7863"，用户第一次双击才不会撞上那条 fail-fast。
const defaultConfig = `{
  "listen": "127.0.0.1:7863",
  "api_key": "",
  "auth_dir": "./auths",
  "state_file": "./data/state.json",
  "admin": { "enabled": true },
  "global": { "enabled": true }
}
`

// ensureConfig 配置文件不存在时写一份最小配置（已存在则原样不动）。
func ensureConfig(cfgPath string) error {
	if _, err := os.Stat(cfgPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, []byte(defaultConfig), 0o644); err != nil {
		return err
	}
	log.Printf("已生成默认配置 %s（端口 %s，可在「输出 API」页修改）", cfgPath, defaultListen)
	return nil
}

// ---------------------------------------------------------------- 窗口几何
//
// 这两个系统调用 x/sys 没有封装，按仓库里 MessageBoxW 的先例裸调 user32。
// 全部是只读查询 + 一次摆位，不碰窗口样式，所以不影响 WebView2 的宿主行为。

// rECT 与 Win32 RECT 内存布局一致（四个 int32）。
type rECT struct{ Left, Top, Right, Bottom int32 }

// spiGetWorkArea 是 SystemParametersInfoW 的 SPI_GETWORKAREA。
const spiGetWorkArea = 0x0030

var (
	user32ge             = windows.NewLazySystemDLL("user32.dll")
	procGetSystemMetrics = user32ge.NewProc("GetSystemMetrics")
	procSystemParameters = user32ge.NewProc("SystemParametersInfoW")
	procGetWindowRect    = user32ge.NewProc("GetWindowRect")
	procSetWindowPos     = user32ge.NewProc("SetWindowPos")
	procGetDpiForSystem  = user32ge.NewProc("GetDpiForSystem")
)

// systemDPI 主屏 DPI（GetDpiForSystem）。本进程声明了 PerMonitorV2，所以窗口还没
// 建出来时拿不到 per-window DPI，用系统这个值做启动尺寸换算；拿不到（老系统）退回 96。
func systemDPI() int {
	if d, _, _ := procGetDpiForSystem.Call(); d >= 72 && d <= 480 {
		return int(d)
	}
	return 96
}

// dipToPx / pxToDip 设备无关像素（DIP）与物理像素互换。
//
// 为什么必须有：PerMonitorV2 进程里 CreateWindowExW、WM_GETMINMAXINFO、工作区
// 这些收发/返回的都是**物理像素**，而页面里的布局断点（1200/1400px）和「960x640
// 才不会散架」说的都是 **CSS 像素 == DIP**。两者在 100% 缩放下数值相同，于是
// 一直没人发现；到了 125%~150% 缩放的笔记本屏上，物理 1280 只等于 CSS 1024，
// 首屏就掉进更窄的断点、开始换行。
func dipToPx(dip, dpi int) int {
	if dpi <= 0 {
		return dip
	}
	return (dip*dpi + 48) / 96
}

func pxToDip(px, dpi int) int {
	if dpi <= 0 {
		return px
	}
	return (px*96 + dpi/2) / dpi
}

// primaryWorkArea 返回主屏工作区（已扣掉任务栏）的像素矩形。
// ok=false 表示两种算法都拿不到，调用方自己退回默认值。
func primaryWorkArea() (rECT, bool) {
	var r rECT
	ret, _, _ := procSystemParameters.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&r)), 0)
	if ret != 0 && r.Right > r.Left && r.Bottom > r.Top {
		return r, true
	}
	// 退路：整屏尺寸（含任务栏），至少保证窗口落在屏幕里。
	sw, _, _ := procGetSystemMetrics.Call(0) // SM_CXSCREEN
	sh, _, _ := procGetSystemMetrics.Call(1) // SM_CYSCREEN
	if int32(sw) <= 0 || int32(sh) <= 0 {
		return r, false
	}
	return rECT{Right: int32(sw), Bottom: int32(sh)}, true
}

// defaultWindowSize 按主屏工作区算启动尺寸：
// 宽取工作区的 3/4、高取 6/7，再夹在 [1280x860, 1480x1080] 内，
// 最后不允许超过工作区本身。返回的是 **DIP（CSS 像素）**，不是物理像素。
//
// 为什么不是写死：以前固定 1280x860，在 2560x1080 的主屏上只占一半宽，
// 首屏 5 个 KPI 还会因为 1400px 断点掉到 3 列，白白浪费右半边屏幕。
//
// 为什么单位必须是 DIP：页面布局断点（1200 / 1400px）与「960x640 才不会散架」
// 都是 CSS 像素口径。工作区拿回来的物理像素只在 100% 缩放时才恰好等于 DIP，
// 高 DPI 笔记本屏（125%~150%）上若直接拿物理像素当 CSS 像素去算窗口尺寸，页面
// 视口会比预期窄一大截，首屏直接掉到 2 列并开始换行 —— 就是「小屏尺寸没变、
// 窗口变小了」那个现象。这里统一在 DIP 域里计算与裁剪。
func defaultWindowSize() (int, int) {
	const (
		minW, minH = 1280, 860
		maxW, maxH = 1480, 1080
	)
	dpi := systemDPI()
	wa, ok := primaryWorkArea()
	if !ok {
		return minW, minH
	}
	// 物理像素 → DIP：断了缩放差异，后面的 3/4、6/7 与区间夹取才在同一口径下。
	workW := pxToDip(int(wa.Right-wa.Left), dpi)
	workH := pxToDip(int(wa.Bottom-wa.Top), dpi)
	w := workW * 3 / 4
	h := workH * 6 / 7
	if w < minW {
		w = minW
	}
	if h < minH {
		h = minH
	}
	if w > maxW {
		w = maxW
	}
	if h > maxH {
		h = maxH
	}
	// 极窄屏：宁可小于 minW 也别超出去，否则标题栏会被推到屏幕外。
	if w > workW {
		w = workW
	}
	if h > workH {
		h = workH
	}
	return w, h
}

// centerWindowInWorkArea 把窗口摆到主屏工作区正中。
//
// 库自带的 Center 用 GetSystemMetrics(SM_CXSCREEN/CYSCREEN) 按整屏算位置，
// 任务栏在底部时窗口整体偏下、底部会被压住；这里按工作区重算一次。
func centerWindowInWorkArea(hwnd uintptr, w, h int) {
	if hwnd == 0 {
		return
	}
	wa, ok := primaryWorkArea()
	if !ok {
		return
	}
	// 优先用 GetWindowRect 的实测外框，避开 DPI 换算和标题栏宽度的猜测。
	ow, oh := w, h
	var r rECT
	if ret, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r))); ret != 0 {
		if cw, ch := int(r.Right-r.Left), int(r.Bottom-r.Top); cw > 0 && ch > 0 {
			ow, oh = cw, ch
		}
	}
	workW := int(wa.Right - wa.Left)
	workH := int(wa.Bottom - wa.Top)
	x := int(wa.Left) + (workW-ow)/2
	y := int(wa.Top) + (workH-oh)/2
	if x < int(wa.Left) {
		x = int(wa.Left)
	}
	if y < int(wa.Top) {
		y = int(wa.Top)
	}
	const (
		swpNoZOrder   = 0x0004
		swpNoActivate = 0x0010
	)
	_, _, _ = procSetWindowPos.Call(hwnd, 0, uintptr(x), uintptr(y),
		uintptr(ow), uintptr(oh), swpNoZOrder|swpNoActivate)
}

func setupLogging(deployDir string) {
	log.SetFlags(log.LstdFlags)
	dir := filepath.Join(deployDir, "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.SetOutput(io.Discard)
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "desktop.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.SetOutput(io.Discard)
		return
	}
	log.SetOutput(io.MultiWriter(f))
}

func waitSignal() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	<-ch
}

func fatal(msg string) {
	log.Printf("FATAL: %s", msg)
	messageBox("Free2API 桌面控制台", msg)
	os.Exit(1)
}

// messageBox 在 GUI 子系统下没有控制台可用，出错只能靠弹窗让人看见。
func messageBox(title, text string) {
	user32 := windows.NewLazySystemDLL("user32.dll")
	proc := user32.NewProc("MessageBoxW")
	t, _ := windows.UTF16PtrFromString(title)
	m, _ := windows.UTF16PtrFromString(text)
	const mbIconError = 0x00000010
	_, _, _ = proc.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), mbIconError)
}
