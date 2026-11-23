//go:build !windows

package maint

import (
	"errors"
	"os"
	"syscall"
)

// lockFile 用内核 flock 拿互斥锁。
//
// 为什么不是 O_CREATE|O_EXCL 标记文件：标记文件在"持锁进程被 SIGKILL"时不会消失，
// 下一个进程只能靠 mtime 猜"是不是死了"，猜错就是十分钟不保鲜。
// flock 的锁属于文件描述符，进程一死内核立刻放锁 —— 这类问题根本不会出现。
//
// 返回 busy=true 表示别人持锁（不是错误）。
func lockFile(path string) (f *os.File, busy bool, err error) {
	f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return f, false, nil
}

// unlockFile 放锁并关文件（flock 随 fd 关闭自动释放，显式 LOCK_UN 只为不依赖顺序）。
func unlockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}
