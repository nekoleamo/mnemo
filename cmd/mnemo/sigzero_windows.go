//go:build windows

package main

import "os"

// sigZero Windows 上的保守实现：拿不到 `kill -0` 的语义，所以直接返回 nil 让调用方
// 按"进程可能还活着"处理 —— 宁可让人去删残留锁，也不要两份评测同时跑。
func sigZero() os.Signal { return nil }
