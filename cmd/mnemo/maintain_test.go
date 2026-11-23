package main

import "testing"

// TestAutoProposeLimitFollowsBacklog 抽取限额跟着待审积压走（积压多就少抽）。
//
// 为什么钉：固定 8 条时一天两轮 ≈ 16 条新增，而人一周末审一次 ——
// provisional 会稳定堆在 15 条以上（2026-11-27 实测）。
func TestAutoProposeLimitFollowsBacklog(t *testing.T) {
	if got := noteProposeLimit(0); got.limit != 20 || got.perSession != 2 {
		t.Fatalf("没积压应多抽（20/2），实际 %+v", got)
	}
	if got := noteProposeLimit(12); got.limit != 10 || got.perSession != 1 {
		t.Fatalf("中等积压应收敛（10/1），实际 %+v", got)
	}
	if got := noteProposeLimit(30); got.limit != 4 || got.perSession != 1 {
		t.Fatalf("积压多了应更保守（4/1），实际 %+v", got)
	}
}
