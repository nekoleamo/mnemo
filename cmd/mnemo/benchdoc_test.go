package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/docs"
)

// TestBenchDocReportsHitAt3 造 3 条假集，断言 hit@k / MRR / 漏召回算得对。
//
// 为什么这条必须有：doc-30 的分数是 A1 与 A2 的**判据**（"+≥3 条"、"累计 +≥5"），
// 指标算错一个位置就等于整轮结论作废。这里把"命中判定只看文件、排名按第一次出现的 rel"
// 钉死，并覆盖 rank=1 / rank=3 / 完全没进前 8 三种情形。
func TestBenchDocReportsHitAt3(t *testing.T) {
	cases := []docCase{
		{Q: "甲", Kind: "释义", Rel: "docs/a.md"},
		{Q: "乙", Kind: "释义", Rel: "docs/b.md"},
		{Q: "丙", Kind: "跨语言", Rel: "docs/c.md"},
	}
	find := func(q string, limit int) ([]docs.Hit, error) {
		if limit != 8 {
			t.Fatalf("评测必须请求 8 条（hit@8 的分母），得到 %d", limit)
		}
		switch q {
		case "甲":
			return []docs.Hit{{Rel: "docs/a.md"}, {Rel: "docs/z.md"}}, nil
		case "乙":
			return []docs.Hit{{Rel: "docs/x.md"}, {Rel: "docs/y.md"}, {Rel: "docs/b.md"}}, nil
		default:
			// 真值不在前 8 里（这里是"没命中"）
			return []docs.Hit{{Rel: "docs/x.md"}, {Rel: "docs/y.md"}}, nil
		}
	}
	stats, misses, err := docEval(cases, find)
	if err != nil {
		t.Fatal(err)
	}
	if len(misses) != 1 {
		t.Fatalf("应有 1 条漏召回，得到 %d：%v", len(misses), misses)
	}
	if !strings.Contains(misses[0], "docs/c.md") || !strings.Contains(misses[0], "docs/x.md") {
		t.Fatalf("漏召回样例应写出真值与实际首条：%s", misses[0])
	}
	a := stats["释义"]
	if a == nil {
		t.Fatal("缺 释义 的聚合行")
	}
	if a.n != 2 || a.h1 != 1 || a.h3 != 2 || a.h8 != 2 {
		t.Fatalf("释义 n/h1/h3/h8 = %d/%d/%d/%d，期望 2/1/2/2", a.n, a.h1, a.h3, a.h8)
	}
	// MRR = (1 + 1/3) / 2
	if want := (1 + 1.0/3.0) / 2; math.Abs(a.mrr()-want) > 1e-9 {
		t.Fatalf("释义 MRR = %.4f，期望 %.4f", a.mrr(), want)
	}
	if c := stats["跨语言"]; c == nil || c.n != 1 || c.h8 != 0 || c.mrr() != 0 {
		t.Fatalf("跨语言那条应全零：%+v", c)
	}
}

// TestBenchDocAcceptsAlso 真理不唯一时（同一标识符在两份文档里各讲一遭）也算命中。
//
// 为什么需要：`queries.jsonl` 就是因为 30 条里 27 条真值不唯一而退场的 ——
// 硬指定唯一文件，考的是“作者先写哪份”，不是“能不能找到答案”。
func TestBenchDocAcceptsAlso(t *testing.T) {
	cases := []docCase{{Q: "甲", Kind: "精确串", Rel: "docs/a.md", Also: []string{"docs/b.md"}}}
	find := func(string, int) ([]docs.Hit, error) {
		return []docs.Hit{{Rel: "docs/x.md"}, {Rel: "docs/b.md"}}, nil
	}
	stats, _, err := docEval(cases, find)
	if err != nil {
		t.Fatal(err)
	}
	if a := stats["精确串"]; a == nil || a.h3 != 1 || a.h1 != 0 {
		t.Fatalf("also 里的文件在第 2 名时应算 hit@3 不算 hit@1：%+v", a)
	}
}

// TestReadDocSetRequiresRel 没有 rel 的条目必须直接报错（否则它会被算成"永远没命中"，
// 悄悄拉低分母）。
func TestReadDocSetRequiresRel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(path, []byte(`{"q":"甲","kind":"释义"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readDocSet(path); err == nil {
		t.Fatal("没有 rel 的条目应该报错（真值是文件，缺了就没法判对错）")
	}
	// 注释与空行要跳过，正常条目要能读出来
	good := filepath.Join(dir, "good.jsonl")
	body := "# 注释\n\n" + `{"q":"甲","kind":"释义","rel":"docs/a.md","phrase":"x"}` + "\n"
	if err := os.WriteFile(good, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cases, err := readDocSet(good)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 || cases[0].Rel != "docs/a.md" || cases[0].Phrase != "x" {
		t.Fatalf("读出来的条目不对：%+v", cases)
	}
}
