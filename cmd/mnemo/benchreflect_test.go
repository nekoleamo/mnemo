package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/reflect"
)

// TestReflectEvalMetrics 指标算得对：命中任意一条期望引用就算找到（或关系），
// 名次决定 hit@1/@3 与 MRR，"平均证据数"度量"多给"。
func TestReflectEvalMetrics(t *testing.T) {
	cases := []reflectCase{
		{Q: "第一条", Expect: []string{"note:1"}},           // 期望就在第 1
		{Q: "第二条", Expect: []string{"fact:9", "note:2"}}, // 第 2 命中（或关系里的第二个）
		{Q: "第三条", Expect: []string{"note:9"}},           // 完全没找到
	}
	build := func(q string) (*reflect.Result, error) {
		switch q {
		case "第一条":
			return &reflect.Result{Items: []reflect.Item{{Kind: "note", Ref: "[note:1]"}}}, nil
		case "第二条":
			return &reflect.Result{Items: []reflect.Item{
				{Kind: "note", Ref: "[note:1]"},
				{Kind: "note", Ref: "[note:2]"},
			}}, nil
		}
		return &reflect.Result{Items: []reflect.Item{{Kind: "session", Ref: "[sess:01a0]"}}}, nil
	}
	stats, misses, err := reflectEval(cases, build)
	if err != nil {
		t.Fatal(err)
	}
	a := stats["未分类"]
	if a == nil || a.n != 3 {
		t.Fatalf("应聚合 3 条：%+v", stats)
	}
	if a.h1 != 1 || a.h3 != 2 || a.h8 != 2 {
		t.Fatalf("hit@1/@3/@8 算错了：%+v", a)
	}
	wantMRR := 1.0 + 0.5
	if diff := a.mrr()*3 - wantMRR; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("MRR 应为 %.2f，得到 %.2f", wantMRR/3, a.mrr())
	}
	if a.items != 4 {
		t.Fatalf("平均证据数分母应合计 4 条：%d", a.items)
	}
	if len(misses) != 1 || !strings.Contains(misses[0], "note:9") {
		t.Fatalf("漏的那条要报出来：%v", misses)
	}
}

// TestReadReflectSet 套集格式校验：缺 q / 缺 expect 直接报错（静默跳过 = 分母被悄悄改掉）。
func TestReadReflectSet(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "ok.jsonl")
	if err := os.WriteFile(good, []byte("# 注释行\n\n{\"q\":\"为什么\",\"expect\":[\"note:1\"]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cs, err := readReflectSet(good)
	if err != nil || len(cs) != 1 || cs[0].Expect[0] != "note:1" {
		t.Fatalf("读套集失败：%v %+v", err, cs)
	}
	for name, body := range map[string]string{
		"缺 expect": `{"q":"为什么"}` + "\n",
		"缺 q":      `{"expect":["note:1"]}` + "\n",
		"不是 JSON":  `{"q":` + "\n",
	} {
		p := filepath.Join(dir, fmt.Sprintf("%s.jsonl", strings.ReplaceAll(name, " ", "-")))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readReflectSet(p); err == nil {
			t.Fatalf("%s：应当报错", name)
		}
	}
}
