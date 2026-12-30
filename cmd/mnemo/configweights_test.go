package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestConfigWeights 权重注册表的三个出口：库内权重、全量旋钮表、清空。
//
// F2 的目的不是"多一条命令"，而是让"系统有哪些旋钮"能被一条命令回答 ——
// 以前只能 rg 代码库。这条守的是：全量表覆盖所有通道、生效值能反映 meta 覆盖、
// 清空能回到默认。
func TestConfigWeights(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	// 空库：库内没有权重
	out, err := runCLI(t, "config", "weights", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("weights ls: %v\n%s", err, out)
	}
	if !strings.Contains(out, "没有权重") {
		t.Fatalf("空库应提示没有权重：\n%s", out)
	}

	// 全量表：53 个旋钮、按通道分组、带说明
	out, err = runCLI(t, "config", "weights", "all", "--db", dbPath)
	if err != nil {
		t.Fatalf("weights all: %v\n%s", err, out)
	}
	for _, want := range []string{"[融合]", "[先验]", "[笔记]", "[页]", "[会话卡]", "[文档]", "[向量]",
		"MNEMO_PRIOR_NOTE", "MNEMO_RRF_K"} {
		if !strings.Contains(out, want) {
			t.Fatalf("全量表缺 %q：\n%s", want, out)
		}
	}

	// 写库 → 全量表要标出"被 meta 覆盖"
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetWeights(map[string]float64{"MNEMO_PRIOR_NOTE": 0.55}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	out, err = runCLI(t, "config", "weights", "all", "--channel", "笔记", "--json", "--db", dbPath)
	if err != nil {
		t.Fatalf("weights all --json: %v\n%s", err, out)
	}
	var rows []struct {
		Key, Channel, Default, Value, Source string
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("--json 不合法：%v\n%s", err, out)
	}
	found := false
	for _, r := range rows {
		if r.Key == "MNEMO_PRIOR_NOTE" {
			found = true
			if r.Source != "meta" || r.Value != "0.55" {
				t.Fatalf("应显示 meta 覆盖：%+v", r)
			}
		}
	}
	if !found {
		t.Fatalf("笔记通道应含 MNEMO_PRIOR_NOTE：%+v", rows)
	}

	// 清空 → 回到默认
	if out, err := runCLI(t, "config", "weights", "clear", "--db", dbPath); err != nil {
		t.Fatalf("clear: %v\n%s", err, out)
	}
	out, err = runCLI(t, "config", "weights", "all", "--channel", "笔记", "--json", "--db", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rows = nil
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Key == "MNEMO_PRIOR_NOTE" && r.Source != "default" {
			t.Fatalf("清空后应回到 default：%+v", r)
		}
	}
}

// TestConfigWeightsAllJSONIsArray `config weights all --json` 的 rows 必须是数组（空也得是 []）。
func TestConfigWeightsAllJSONIsArray(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "config", "weights", "all", "--json", "--db", dbPath)
	if err != nil {
		t.Fatalf("config weights all --json: %v\n%s", err, out)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("config weights all --json 不是合法数组：%v\n%s", err, out)
	}
	if len(rows) == 0 {
		t.Fatalf("全量旋钮表不该为空：%s", out)
	}
	// 过滤到不存在的通道：空结果必须是 [] 而不是 null
	out, err = runCLI(t, "config", "weights", "all", "--json", "--channel", "不存在的通道", "--db", dbPath)
	if err != nil {
		t.Fatalf("config weights all --json --channel: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(out); got != "[]" {
		t.Fatalf("空结果应输出 []，得到 %q", got)
	}
}
