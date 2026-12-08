package retrieve

import "testing"

// TestIsShortENQuery 短英文查询的形状判定（覆盖重排的"标识符查询"开口）。
//
// 为什么钉（2026-12-08）：multi-pages 全是 1~5 词的英文标识符查询、一个问号都没有，
// 覆盖重排（要求带问号）在它上面从来不开火；给它开一道"2~3 词纯 ASCII"的口子之后
// hit@1 7→8、hit@3 10→12，而 12~20 词的 en-80 / en-holdout 一位不动（它们走的还是问号闸）。
func TestIsShortENQuery(t *testing.T) {
	yes := []string{"defaultModel settings", "a b c", "npm err 404", "mole pro"}
	for _, q := range yes {
		if !isShortENQuery(q) {
			t.Fatalf("%q 应算短英文查询", q)
		}
	}
	no := []string{
		"defaultModel",                     // 1 个词：单关键词查询不许进（会改 needles 的排序）
		"a b c d",                          // 4 个词：该走"带问号"那条闸
		"沙箱 构建 脚本",                         // 中文：走 longCJKQuery 那条路
		"ls -la ~/.pi",                     // 路径/波浪号：标识符闸之外
		"ERROR: cannot find module 'yaml'", // 引号与标点：错误原文类查询
	}
	for _, q := range no {
		if isShortENQuery(q) {
			t.Fatalf("%q 不该算短英文查询", q)
		}
	}
}

// TestCovRerankShortENGate 开关与两条闸的关系（带问号的老路不许被改）。
func TestCovRerankShortENGate(t *testing.T) {
	t.Setenv("MNEMO_COV_RERANK", "1")
	t.Setenv("MNEMO_COV_RERANK_QONLY", "1")

	// ① 短英文查询：不要求问号，默认开
	t.Setenv("MNEMO_COV_RERANK_SHORT_EN", "1")
	if !covRerankOK("defaultModel settings", "defaultmodel settings") {
		t.Fatal("短英文查询应当进覆盖重排")
	}
	// ② 关掉开关就回到旧口径（没有问号 → 不重排）
	t.Setenv("MNEMO_COV_RERANK_SHORT_EN", "0")
	if covRerankOK("defaultModel settings", "defaultmodel settings") {
		t.Fatal("关掉 SHORT_EN 后短英文查询不该重排")
	}
	// ③ 长英文查询（en-80 / en-holdout 的形状）没有问号时：开关开了也不许进
	t.Setenv("MNEMO_COV_RERANK_SHORT_EN", "1")
	long := "how do i make the windows push sync faster after the rewrite of the commit pipeline"
	if covRerankOK(long, long) {
		t.Fatal("长英文查询没有问号时不该重排（这一条是 en-holdout −18 条 @1 的护栏）")
	}
	// ④ 带问号的长问句：老路不变
	q := "how do i make the windows push sync faster after the rewrite of the commit pipeline?"
	if !covRerankOK(q, q) {
		t.Fatal("带问号的长问句应照旧进覆盖重排")
	}
}
