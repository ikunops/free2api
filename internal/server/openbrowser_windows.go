//go:build windows

package server

import (
	"os/exec"
	"syscall"
)

// openSystemBrowser 用系统默认浏览器打开 URL（与 wb-switch 的 opener 同思路）。
// 用 rundll32 url.dll,FileProtocolHandler 走 Shell 默认关联，不需要 cmd /c start 的引号拼接；
// HideWindow 避免弹一个黑框。注意它只负责「启动浏览器」，不会把 WebView2 的会话带过去。
func openSystemBrowser(rawURL string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}