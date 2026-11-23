package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBenchDistill 蒸馏工具的输出契约：训练集拟合 + 留出集判决 + 权重表。
//
// 判据本身（学不学得出）在真语料上量（docs/bench-tuning.md §50，结论是学不出）。
// 这条测试只守"工具没坏"：特征能取到、模型能训、留出集数字能算、判决会给。
func TestBenchDistill(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	// 25 条查询（≥20 才允许训练），真值都是 fixture 里那一场会话
	mk := func(name string, n int) string {
		path := filepath.Join(dir, name)
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for i := 0; i < n; i++ {
			row := map[string]string{
				"q":              fmt.Sprintf("沙箱里跑构建脚本总失败 第%d次", i),
				"kind":           "title",
				"expect_session": "01cli0000-aaaa-bbbb-cccc-dddddddddddd",
			}
			b, _ := json.Marshal(row)
			fmt.Fprintln(f, string(b))
		}
		return path
	}
	train := mk("train.jsonl", 25)
	hold := mk("hold.jsonl", 5)

	out, err := runCLI(t, "bench", "distill", "--db", dbPath, "--train", train, "--test", hold)
	if err != nil {
		t.Fatalf("distill: %v\n%s", err, out)
	}
	for _, want := range []string{"训练集", "留出集", "权重", "判决"} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺 %q：\n%s", want, out)
		}
	}
	// 权重表必须覆盖所有特征（漏一个就说明 Names/Row 顺序错位）
	for _, name := range []string{"log_score", "title_overlap", "vec_cos"} {
		if !strings.Contains(out, name) {
			t.Fatalf("权重表缺 %q：\n%s", name, out)
		}
	}
	// --json 要能机器读
	out, err = runCLI(t, "bench", "distill", "--db", dbPath, "--train", train, "--test", hold, "--json")
	if err != nil {
		t.Fatalf("distill --json: %v\n%s", err, out)
	}
	var got struct {
		Train   map[string]any   `json:"train"`
		Holdout []map[string]any `json:"holdout"`
		Weights []map[string]any `json:"weights"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("--json 不是合法 JSON：%v\n%s", err, out)
	}
	if got.Train == nil || len(got.Holdout) != 1 || len(got.Weights) == 0 {
		t.Fatalf("--json 结构不完整：%+v", got)
	}
	// 训练集太小要明确报错（不是静默出一组假权重）
	small := mk("small.jsonl", 3)
	if out, err := runCLI(t, "bench", "distill", "--db", dbPath, "--train", small); err == nil {
		t.Fatalf("训练集 <20 条应报错：\n%s", out)
	}
}
