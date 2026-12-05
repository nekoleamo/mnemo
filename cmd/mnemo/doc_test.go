package main

import (
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 文档段向量的开关必须**真的**关掉这条路（2026-12-05）。
//
// 修之前：`doc find` / `bench doc` / 增量建向量 都只查 `tier.Usable(db,"doc-vector")`
// （= pro 档允许），不读 `modelcfg.Enabled` —— 于是 `mnemo model off doc-vector` 一点作用都没有，
// 正是本项目明令讨厌的"显示有、行为无"的假开关（`internal/tokenize` 先例已删过一次）。
func TestDocVectorSwitchGatesLane(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_DOC_VECTOR", "")
	t.Setenv("MNEMO_TIER", "pro")

	if !docVectorOn(db) {
		t.Fatal("pro 档下默认该开（Default true）")
	}
	if err := modelcfg.SetEnabled(db, "doc-vector", false); err != nil {
		t.Fatal(err)
	}
	if docVectorOn(db) {
		t.Fatal("model off 之后这条路该真的关掉")
	}
	// 关掉之后 doc find 不该再走向量路（w=0，理由记 off 而不是 tier）
	out, _ := runCLI(t, "doc", "find", "沙箱", "--json", "--db", dbPath)
	if strings.Contains(out, `"weight":2`) || strings.Contains(out, `"weight": 2`) {
		t.Fatalf("关掉开关后向量权重应为 0：\n%s", out)
	}
}
