package tier

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestDocCapabilityTableUpToDate 文档里的能力表必须等于 `tier.MarkdownTable()` 的输出。
//
// 为什么钉：这张表在 docs/架构-档位边界.md 里自称"唯一事实源"的镜像，实测却是手抄的，
// 2026-12-04 核对时少了 9 条、多了 3 条（多出来的 `pseudo-doc` / `page-cluster` 早已删除）。
// 读者按它判断"base 能干什么"，读到旧账就是错误决策。改表就必须重新生成这一段：
//
//	mnemo model ls --format md
func TestDocCapabilityTableUpToDate(t *testing.T) {
	const doc = "../../docs/架构-档位边界.md"
	raw, err := os.ReadFile(doc)
	if err != nil {
		t.Fatalf("读 %s：%v", doc, err)
	}
	s := string(raw)
	const begin, end = "<!-- 能力表:begin -->", "<!-- 能力表:end -->"
	i, j := strings.Index(s, begin), strings.Index(s, end)
	if i < 0 || j < 0 || j < i {
		t.Fatalf("%s 里找不到 %s / %s 标记（表必须放在标记之间才能被比对）", doc, begin, end)
	}
	got := strings.TrimSpace(s[i+len(begin) : j])
	want := strings.TrimSpace(MarkdownTable())
	if got != want {
		// 只报差异的行数与第一处差异，别把整张表糊到测试输出里。
		g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
		first := -1
		for k := 0; k < len(g) && k < len(w); k++ {
			if g[k] != w[k] {
				first = k
				break
			}
		}
		msg := "文档能力表与 internal/tier 不一致（改表后用 `mnemo model ls --format md` 重新生成）"
		if first >= 0 {
			msg += "\n第一处差异在第 " + itoa(first+1) + " 行：\n  文档： " + g[first] + "\n  代码： " + w[first]
		}
		msg += "\n行数：文档 " + itoa(len(g)) + " · 代码 " + itoa(len(w))
		t.Fatal(msg)
	}
}

// TestMarkdownTableCoversEveryCapability 渲染不许漏项/多行（表是照抄 All 的，别在这里加过滤）。
func TestMarkdownTableCoversEveryCapability(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(MarkdownTable()), "\n")
	if len(lines) != len(all)+2 { // 表头 + 分隔线
		t.Fatalf("表行数 %d，期望 all(%d)+2", len(lines), len(all))
	}
	for _, c := range all {
		if !strings.Contains(MarkdownTable(), "| `"+c.Key+"` |") {
			t.Fatalf("%s 没出现在表里", c.Key)
		}
	}
}

// TestNotesCarryProvenance 数字必须带口径：Note 里出现 hit@k 三元组时，
// Evidence 必须点名评测集（Set）。
//
// 为什么钉：2026-12-04 对账发现同一句"复述 60"在两处是 5/13/18→10/21/27（n=28）
// 与 12/21/34→17/42/51（n=60）。两套都对，但没写集名/分母/日期的那个数字
// 会让读者按错的基线做决策 —— 而这种错**测试抓不到数值真假**，只能抓"有没有交代口径"。
func TestNotesCarryProvenance(t *testing.T) {
	// 命中 "a/b/c" 这类三元组（允许小数：密度 0.31/0.35/0.10 同样算"实测数字"）。
	triple := regexp.MustCompile(`\d+(?:\.\d+)?/\d+(?:\.\d+)?/\d+(?:\.\d+)?`)
	for _, c := range all {
		if !triple.MatchString(c.Note) {
			continue
		}
		if c.Evidence.Set == "" {
			t.Fatalf("%s 的 Note 里写了 hit@k 三元组，但 Evidence.Set 是空的：\n  %s\n"+
				"把数字搬进 Evidence{Set, Date, N, Base, Pro}，Note 只留结论。", c.Key, c.Note)
		}
	}
}

// TestEvidenceShape Evidence 自身的形式：有 Base/Pro 就必须有 Set；日期格式要对。
func TestEvidenceShape(t *testing.T) {
	for _, c := range all {
		e := c.Evidence
		if (e.Base != "" || e.Pro != "") && e.Set == "" {
			t.Fatalf("%s 有实测数字却没有 Set（哪套集？）", c.Key)
		}
		if e.Date != "" {
			if _, err := time.Parse("2006-01-02", e.Date); err != nil {
				t.Fatalf("%s 的 Evidence.Date 不是 YYYY-MM-DD：%q", c.Key, e.Date)
			}
		}
		if e.N < 0 {
			t.Fatalf("%s 的 Evidence.N 是负数：%d", c.Key, e.N)
		}
	}
}
