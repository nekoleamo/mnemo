//go:build !windows

package main

import (
	"os"
	"syscall"
)

// sigZero 信号 0：只探测进程在不在，不改变它的状态（`kill -0`）。
// Windows 没有这个语义，那边由 sigzero_windows.go 给出保守实现。
func sigZero() os.Signal { return syscall.Signal(0) }
