//go:build windows

package main

import "syscall"

// createNoWindow 是 Windows 的 CREATE_NO_WINDOW（0x08000000）：
// 不弹控制台窗口。Windows 上没有 Setsid，等价需求是"别在用户面前闪一个黑框"。
const createNoWindow = 0x08000000

// detachedProcAttr Windows 版：新进程组 + 不建窗口。
//
// 两个 flag 都必要：
//   - CREATE_NEW_PROCESS_GROUP(0x200) 让子进程不受父进程控制台事件影响（父进程被 Ctrl+C 杀掉时它继续跑）；
//   - CREATE_NO_WINDOW 避免下方闪窗。
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		CreationFlags: createNoWindow | 0x00000200, // CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP
		HideWindow:    true,
	}
}
