package main

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 注释里的实测数字也必须带口径（R3，2026-12-04）。
//
// 为什么只查注释：散文（docs/README）里出现三元组的地方已经用 Evidence（能力表）
// 或"当前基线在 docs/实测与基线.md"交代过了；而**代码注释**里的数字最容易变成孤儿 ——
// 改完代码忘了改注释，几年后有人拿它当"现状"做决策。
//
// 判据：`\d+/\d+/\d+` 形式的 hit@k 三元组，必须与一个已知集名（needles-950 / 950 /
// paraphrase-60 / 复述 / notes-20 / xling / en-80 / en-holdout / en-facts / doc-30 / rel-set 等）
// 或一个日期（YYYY-MM-DD）出现在**同一个注释块**里。同一块里没有 → 红。
var (
	// 连续的数字斜杠序列（可能不止三段：`1/8/16/32/64` 是批量大小，不是 hit@k）
	commentNumRun = regexp.MustCompile(`\d+(?:\.\d+)?(?:/\d+(?:\.\d+)?)+`)
	// 集名 / 日期 / `bench-tuning` 的 §N 都算交代了出处（§N 就是那本账的坐标）
	commentSetRef = regexp.MustCompile(`(?i)(needles|950|paraphrase|复述|notes-20|xling|en-80|en-holdout|en-facts|doc-30|rel-set|memory-\d+|\d{4}-\d{2}-\d{2}|§\d+)`)
)

// exampleComments 明确是"格式示例"的注释块（不是实测数字），按稳定子串登记。
//
// 为什么不用行号：行号会随改动漂移，而这类误报必须"一劳永逸"地压掉，
// 否则下一个人只会把这条测试注释掉。子串取自那块的语义本身，改语义时它自然会失配 → 需要重新确认。
var exampleComments = []struct{ file, needle, why string }{
	{"internal/entity/entity.go", "当成了端口 12/1/34", "这是「被误当成端口」的举例，不是实测数字"},
	{"internal/tier/tier.go", `如 "5/13/18"`, "Evidence 字段的取值示例"},
	{"cmd/mnemo/ui_trend.go", `"655/660/660"`, "趋势串的格式示例（真值取的是库里那条记录的 set）"},
}

// hitTriple 找出注释块里的 hit@k 三元组。
//
// 两种常见误报要排掉（都是"看着像三元组"）：
//   - `hit@1/3/8`：这是指标名（前面是 @），不是三个数
//   - `1/8/16/32/64`：批量大小（五段），正则按整段匹配后按段数筛掉
func hitTriple(block string) bool {
	for _, m := range commentNumRun.FindAllStringIndex(block, -1) {
		run := block[m[0]:m[1]]
		if strings.Count(run, "/") != 2 {
			continue // 只认恰好三段
		}
		if m[0] > 0 && block[m[0]-1] == '@' {
			continue // hit@1/3/8
		}
		// 紧跟着还有 `/数字` 的话它其实属于更长的序列（正则已经吃掉连续段，这里是双保险）
		if m[1] < len(block) && block[m[1]] == '/' {
			continue
		}
		return true
	}
	return false
}

// isExampleBlock 这块注释是不是"格式示例"（见 exampleComments）。
func isExampleBlock(rel, block string) bool {
	rel = filepath.ToSlash(rel)
	for _, ex := range exampleComments {
		if rel == ex.file && strings.Contains(block, ex.needle) {
			return true
		}
	}
	return false
}

func TestCommentsCarryBenchProvenance(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var missing []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "dist" || name == "bin" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if perr != nil {
			return nil // 语法错不归这条管
		}
		rel, _ := filepath.Rel(root, path)
		for _, cg := range f.Comments {
			var text strings.Builder
			for _, c := range cg.List {
				text.WriteString(c.Text)
				text.WriteString("\n")
			}
			block := text.String()
			if !hitTriple(block) {
				continue
			}
			if commentSetRef.MatchString(block) {
				continue
			}
			if isExampleBlock(rel, block) {
				continue
			}
			line := fset.Position(cg.Pos()).Line
			missing = append(missing, filepath.ToSlash(rel)+":"+itoa(int64(line)))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) > 0 {
		t.Fatalf("这些注释里有 hit@k 三元组却没写是哪套集（或哪次口径）：\n  %s\n"+
			"补一句「口径：<集名> <日期>」，或把数字搬进 internal/tier 的 Evidence。",
			strings.Join(missing, "\n  "))
	}
}
