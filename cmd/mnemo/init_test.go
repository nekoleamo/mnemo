package main

import (
	"strings"
	"testing"
)

// TestInitTierAndEmbedConfig 档位与 pro 档 embedding 目标都要落库（换 embedding 是建库级决定，
// 只靠环境变量会忘；key 永不入库）。
func TestInitTierAndEmbedConfig(t *testing.T) {
	dbPath := t.TempDir() + "/mnemo.db"
	out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", "",
		"--tier", "pro", "--embed-url", "https://embed.example.com/v1", "--embed-model", "Qwen3-Embedding-4B")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if !strings.Contains(out, "档位：pro") || !strings.Contains(out, "embedding：线上 https://embed.example.com/v1") {
		t.Fatalf("init 应回显档位与 embedding 目标:\n%s", out)
	}
	if !strings.Contains(out, "key **未设置**") {
		t.Fatalf("线上服务没 key 时应提示:\n%s", out)
	}
	if strings.Contains(out, "sk-") {
		t.Fatalf("绝不回显 key:\n%s", out)
	}
	// status 也要看得见
	out, err = runCLI(t, "status", "--db", dbPath)
	if err != nil || !strings.Contains(out, "tier=pro") {
		t.Fatalf("status 没显示档位 (err=%v):\n%s", err, out)
	}
	// 非法档位
	if _, err := runCLI(t, "init", "--db", dbPath, "--tier", "超能力"); err == nil {
		t.Fatal("非法 --tier 应该报错")
	}
	// 不带 --tier 时不动既有档位（幂等，不会把 pro 打回 base）
	out, err = runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "档位：") {
		t.Fatalf("没给 --tier 不该改档位:\n%s", out)
	}
	if out, _ := runCLI(t, "status", "--db", dbPath); !strings.Contains(out, "tier=pro") {
		t.Fatalf("档位被意外改回:\n%s", out)
	}
}
