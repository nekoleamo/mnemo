//go:build !windows

package main

import "syscall"

// detachedProcAttr 让维护子进程脱离父进程的会话（Unix）。
//
// Setsid 的意义：`inject` 是每轮被 harness 用 300 ms 超时拉起的短命进程，
// 如果它的子进程跟着同一个进程组，harness 杀超时时会把维护一起杀掉 ——
// 而维护恰恰需要几秒钟才做完。脱离会话后，父进程被杀也不影响它。
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
