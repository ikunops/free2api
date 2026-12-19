//go:build !windows

package server

import (
	"os/exec"
	"runtime"
)

// openSystemBrowser 用系统默认浏览器打开 URL（macOS 用 open，其余走 xdg-open）。
func openSystemBrowser(rawURL string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, rawURL).Start()
}