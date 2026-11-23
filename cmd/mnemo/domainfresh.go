package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/nekoleamo/mnemo/internal/domain"
	"github.com/nekoleamo/mnemo/internal/store"
)

// domainFreshCheck 体检里的「域包 ↔ 评测集是否成对」。
//
// 为什么需要（docs/通用算法.md §5.8 第一条失败模式）：
// 换域最常见的事故是"换了词表/模板，但没有对应的评测集"——于是换域后召回变了，
// 谁也不知道是好是坏。这条检查把"没量"变成看得见的告警。
//
// 三条判定：
//   - 域包载入失败：warn（包坏了，抽取会回退默认包 —— 静默降级最危险）
//   - 非默认域包但没有 bench/golden/<包名>-*.jsonl：warn（没有该域的评测集）
//   - 默认域包：ok（全量评测集就是它的）
func domainFreshCheck(out io.Writer, warn, ok func(string, ...any), db *store.DB) {
	name := domain.Resolve("", metaOr(db, "domain"))
	pack, err := domain.Load(name)
	if err != nil {
		warn("域包 %s 载入失败（抽取会回退默认包，结果不可比）：%v", name, err)
		return
	}
	src := "内置"
	if !pack.Builtin {
		src = "外部"
	}
	sets := evalSetsFor(name)
	switch {
	case name == domain.DefaultName:
		ok("域包 %s（%s，%d 组标记）", pack.Name, src, len(pack.Extract.Markers))
	case len(sets) == 0:
		warn("域包 %s（%s）没有对应的评测集 —— 换域后召回变了也没人知道："+
			"造一个 mnemo bench needles --domain %s --out bench/golden/%s-needles.jsonl",
			pack.Name, src, pack.Name, pack.Name)
	default:
		ok("域包 %s（%s）· 评测集 %d 份（%s）", pack.Name, src, len(sets), strings.Join(sets, ", "))
	}
}

// evalSetsFor 找该域包对应的评测集（bench/golden/<name>-*.jsonl）。
func evalSetsFor(name string) []string {
	matches, err := filepath.Glob(filepath.Join("bench", "golden", name+"-*.jsonl"))
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range matches {
		if strings.HasSuffix(m, ".bak") {
			continue
		}
		out = append(out, filepath.Base(m))
	}
	return out
}

var _ = os.Getenv
