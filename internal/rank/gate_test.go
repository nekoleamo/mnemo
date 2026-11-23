package rank

import "testing"

// TestShapeSkip 挡板只认「查询长得像精确标识符」，不猜语义。
//
// 判据来自 docs/bench-tuning.md §55.5：精确标识符型查询上 title-only listwise 会掉分
// （needles-200：200/200/200 → 186/193/195），复述型查询上 +17 @1。
// 所以这里的样例一半必须跳过、一半必须不跳 —— 两边都错都会让优化变成退化。
func TestShapeSkip(t *testing.T) {
	skip := []struct{ q, why string }{
		{"/Users/x/proj/internal/retrieve/retrieve.go", "路径"},
		{"docs/bench-tuning.md 的性能一节", "路径"},
		{"retrieve.go 里的排序为什么改不动", "文件名"},
		{"retrieve.go:471 那行在干什么", "行号"},
		{"MNEMO_LANE_TRGM 这个开关默认值是多少", "常量/错误码"},
		{"enosys 报错怎么修", "常量/错误码"},
		{"pnpm run build 总是失败", "命令"},
		{"`git rebase -i` 之后怎么回退", "命令"},
		{"错误码 10061 是什么意思", "退出码"},
	}
	for _, tc := range skip {
		got, why := ShapeSkip(tc.q)
		if !got {
			t.Fatalf("%q 应跳过（期望命中 %s）", tc.q, tc.why)
		}
		if why == "" {
			t.Fatalf("%q 跳过时要给出原因", tc.q)
		}
	}

	noSkip := []string{
		"本工程加载外部模块的过程现在顺畅吗",
		"咱们要不要讨论下给系统加进度通知的方案？",
		"刚提交的功能能否与整体架构高度契合",
		"反复出现的那个导入错误到底是哪个包",
		"整个 agent 目录想挪到别的机器又不带密钥",
		"homebrew 装东西总是装两遍然后说失败",
		"",
	}
	for _, q := range noSkip {
		if got, why := ShapeSkip(q); got {
			t.Fatalf("%q 不该跳过（命中 %s）：复述型查询正是深挖 +17 @1 的地方", q, why)
		}
	}
}

// TestShapeSkipMixed xling 是"中文提问 + 英文标识符"的混合集，它本来就不该全跳过也不该全放行。
func TestShapeSkipMixed(t *testing.T) {
	withIdent := "那个 waitgroup 的 add 之后为什么要 done"
	if got, _ := ShapeSkip("worker pool 里那个 sync.WaitGroup 加错会怎样"); got {
		t.Fatalf("自然语言里夹一个类型名不该当作精确标识符：%q", "sync.WaitGroup")
	}
	if got, _ := ShapeSkip(withIdent); got {
		t.Fatalf("纯自然语言不该跳过：%q", withIdent)
	}
}

// TestSkipDeep 三层闸门的边界：真机上该挡的挡干净，复述集一条都不许挡。
func TestSkipDeep(t *testing.T) {
	skip := []string{
		"const map: ThinkingLevelMap = {};",                // 代码行
		"159 matches in 22 files:",                         // 代码行（冒号）
		"* Demonstrates the \"prompt generator\" pattern:", // 代码行（星号）
		"--- 模拟 cask postflight 删标记:",                      // 代码行
		"retrieve.go",                                      // 文件名 + 单词
		"waitgroup",                                        // 无中文单词
		"internal/retrieve",                                // 路径
		"MNEMO_LANE_TRGM 默认值",                              // 常量
	}
	for _, q := range skip {
		if got, why := SkipDeep(q); !got {
			t.Fatalf("%q 应该跳过深挖（否则会掉分）", q)
		} else if why == "" {
			t.Fatalf("%q 跳过时要给原因", q)
		}
	}

	// paraphrase-60 里真实出现过的问法：一条都不许挡（这是 deep +28 @1 的来源）
	keep := []string{
		"服务因路径配错重启泄漏资源，要不要换命令重新安装修复？",
		"请复核自建组件与第三方应用的配合，确认是否还有待优化或需新增的需求？",
		"更新依赖库与拉取远程代码时报错提示版本不存在该如何解决",
		"how do I make the build script incremental for the Go binary",
	}
	for _, q := range keep {
		if got, why := SkipDeep(q); got {
			t.Fatalf("%q 不该跳过（命中 %s）", q, why)
		}
	}
}
