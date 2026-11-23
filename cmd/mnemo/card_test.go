package main

import (
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestCardCommand 建卡 → 列表 → 查看 → 维护顺手建。
func TestCardCommand(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "card", "build", "--db", dbPath)
	if err != nil {
		t.Fatalf("card build: %v\n%s", err, out)
	}
	if !strings.Contains(out, "建卡 1 张") {
		t.Fatalf("应建 1 张卡：\n%s", out)
	}
	ls, err := runCLI(t, "card", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("card ls: %v\n%s", err, ls)
	}
	if !strings.Contains(ls, "01cli000") {
		t.Fatalf("卡列表应有这个会话：\n%s", ls)
	}
	show, err := runCLI(t, "card", "show", "01cli0000", "--db", dbPath)
	if err != nil {
		t.Fatalf("card show: %v\n%s", err, show)
	}
	if !strings.Contains(show, "标题：") || !strings.Contains(show, "事件：") {
		t.Fatalf("card show 输出不完整：\n%s", show)
	}
	// 幂等：已建过就不该重复建
	out, err = runCLI(t, "card", "build", "--db", dbPath)
	if err != nil {
		t.Fatalf("card build2: %v\n%s", err, out)
	}
	if !strings.Contains(out, "建卡 0 张") {
		t.Fatalf("重复建卡应为 0：\n%s", out)
	}
}

// TestInjectUsesCardSummary 注入优先用卡的结论（事件切片常是 JSON 乱码）。
//
// 这条守的是卡的**第二个用途**：召回排序里卡路默认关（实测负收益），
// 但"注入给模型看的那一行"必须用卡——否则注入的常是 `{"command":…` 这种切片。
func TestInjectUsesCardSummary(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 手工写一张卡：结论是本会话该说的话（区别于事件原文）
	if _, err := db.UpsertCard(store.Card{
		SessionID: "01cli0000-aaaa-bbbb-cccc-dddddddddddd",
		Project:   "/tmp/proj",
		Title:     "沙箱里跑构建脚本总失败",
		Digest:    "结论:构建失败根因是沙箱里没有 HOME ; 文件: sandbox.sh",
		EventsN:   4, LastEvent: 4,
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, out)
	}
	if !strings.Contains(out, "构建失败根因是沙箱里没有 HOME") {
		t.Fatalf("注入应使用卡的结论：\n%s", out)
	}
}
