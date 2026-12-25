//go:build windows

package upstream

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// createNoWindow 让子进程（cmd + Node/Electron helper）不分配控制台窗口，
// 避免桌面版（windowsgui）后台取 device token 时闪黑窗。
const createNoWindow = 0x08000000

// shellCommand 用 cmd.exe 执行配置的 shell 命令字符串。
// 注意不能直接 exec.Command("cmd", "/C", command)：Go 的 Windows 参数转义会把
// command 内部的引号转成 \"，cmd.exe 不认，带空格的路径（Program Files）会失败。
// 用 SysProcAttr.CmdLine 传原始命令行，采用 cmd /S /C "<command>" 规范形态。
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	comspec := os.Getenv("COMSPEC")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	cmd := exec.CommandContext(ctx, comspec)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `/d /s /c "` + command + `"`,
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
	return cmd
}