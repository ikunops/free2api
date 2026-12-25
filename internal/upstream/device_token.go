// device_token.go X-Device-Token 的动态/文件兜底读取（与桌面端共用状态）。
//
// 上游对 WBA/global 签到等接口要求官方桌面端 Turing Shield SDK 生成的
// X-Device-Token（v3:...，实测长度约 1000–1100 字节）。宿主有两种注入方式：
//  1. DeviceTokenFile：外部进程把每次刷新的 token 落盘，网关 5 分钟读一次缓存；
//  2. DeviceTokenCmd：网关按需执行命令，把 stdout 的 token 缓存 5 分钟
//     （本机可配 scripts/wba_turing_token.cjs，通过官方 WorkBuddyAI Electron
//     runtime 的 Turing SDK 现取，免手工续期）。
//
// 读取频率限 5 分钟一次缓存，超长（>4KB）或读失败则忽略（优雅降级不注入，不影响主流程）。
package upstream

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"
)

var errDeviceTokenTooLarge = errors.New("device token too large")

// deviceTokenFileTTL 文件/命令读取缓存 TTL。桌面端 SDK 自身也有缓存，这里再兜一层
// 避免每次出站请求都 stat+read 文件或起子进程。
const deviceTokenFileTTL = 5 * time.Minute

// deviceTokenFileMaxLen token 最大字节数。Turing SDK 真实 token 约 1–1.1KB，
// 旧上限 1024 会把真实 token 当异常拒掉；放宽到 4KB 留足版本波动空间。
const deviceTokenFileMaxLen = 4096

// deviceTokenCmdTimeout 命令型取 token 的最长等待（官方 SDK 冷启动实测约 0.3s，
// 留 20s 容错）。
const deviceTokenCmdTimeout = 20 * time.Second

// deviceTokenFileCache 缓存 device token 文件读取结果（path → token+读取时刻）。
type deviceTokenFileCache struct {
	mu      sync.Mutex
	path    string
	token   string
	readAt  time.Time
	lastErr error
}

var dtFileCache = &deviceTokenFileCache{}

// deviceTokenCmdCache 缓存命令型设备 token（cmd → token+读取时刻）。
type deviceTokenCmdCache struct {
	mu     sync.Mutex
	cmd    string
	token  string
	readAt time.Time
}

var dtCmdCache = &deviceTokenCmdCache{}

// readDeviceTokenFile 读取并缓存 device token 文件；5 分钟内复用上次结果。
// 返回空串表示无可用 token（文件未配置 / 读失败 / 内容过长 / 空白）。
func readDeviceTokenFile(path string) string {
	if path == "" {
		return ""
	}
	// 快路径：缓存命中且未过期，直接返回缓存值。注意全程持锁（defer Unlock）——
	// 含 5 分钟一次的过期重读（锁内 os.Stat + os.ReadFile）。调用频率极低
	// （每 5min 最多一次文件 IO，文件上限 4KB），锁内 IO 可接受；若未来出现
	// NFS 挂载 + 高并发的部署形态，再上 singleflight 包住重读段（YAGNI，现在不做）。
	dtFileCache.mu.Lock()
	defer dtFileCache.mu.Unlock()
	if path == dtFileCache.path && time.Since(dtFileCache.readAt) < deviceTokenFileTTL {
		return dtFileCache.token
	}
	// 缓存未命中或过期：重新读文件。
	dtFileCache.path = path
	tok, err := readTrimmedFile(path, deviceTokenFileMaxLen)
	if err != nil {
		// 读失败：清空缓存 token，避免注入过期/错误的值。
		dtFileCache.token = ""
		dtFileCache.lastErr = err
		dtFileCache.readAt = time.Now()
		return ""
	}
	dtFileCache.token = tok
	dtFileCache.lastErr = nil
	dtFileCache.readAt = time.Now()
	return tok
}

// readTrimmedFile 读文件并 trim 首尾空白，超过 maxLen 返回错误（拒绝过长内容）。
func readTrimmedFile(path string, maxLen int) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() > int64(maxLen) {
		return "", errDeviceTokenTooLarge
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// readDeviceTokenCmd 执行配置命令并将 stdout 作为 device token 缓存 5 分钟。
// 成功/失败都会缓存到 readAt（失败缓存空串），避免上游异常时每次请求都起子进程。
// 命令执行不持锁，避免冷启动 20s 阻塞并发请求（并发首次请求最多重复起几次）。
func readDeviceTokenCmd(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	dtCmdCache.mu.Lock()
	if command == dtCmdCache.cmd && time.Since(dtCmdCache.readAt) < deviceTokenFileTTL {
		tok := dtCmdCache.token
		dtCmdCache.mu.Unlock()
		return tok
	}
	dtCmdCache.mu.Unlock()

	tok := runDeviceTokenCmd(command)

	dtCmdCache.mu.Lock()
	dtCmdCache.cmd = command
	dtCmdCache.token = tok
	dtCmdCache.readAt = time.Now()
	dtCmdCache.mu.Unlock()
	return tok
}

func runDeviceTokenCmd(command string) string {
	ctx, cancel := context.WithTimeout(context.Background(), deviceTokenCmdTimeout)
	defer cancel()
	cmd := shellCommand(ctx, command)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" || len(tok) > deviceTokenFileMaxLen || strings.ContainsAny(tok, "\r\n") {
		return ""
	}
	return tok
}