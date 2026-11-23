//go:build windows

package maint

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockFile 用 LockFileEx 拿互斥锁（语义与 Unix flock 一致：进程死掉内核自动释放）。
//
// 用锁文件第一个字节的独占锁；Overlapped 每次新建 —— 解锁用的是同一段偏移，
// 不需要记住上一次的结构体。
func lockFile(path string) (f *os.File, busy bool, err error) {
	f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, err
	}
	err = windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return f, false, nil
}

// unlockFile 解锁并关文件。
func unlockFile(f *os.File) {
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, new(windows.Overlapped))
	_ = f.Close()
}
