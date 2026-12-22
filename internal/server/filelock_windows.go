//go:build windows

package server

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockFileExclusive 对文件加阻塞式独占锁（跨进程）。进程崩溃时由内核自动释放。
func lockFileExclusive(f *os.File) error {
	var ol windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol)
}

func unlockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}