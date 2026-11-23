package retrieve

import "testing"

// TestChineseProseQuery 闸门四态：纯中文长句才开，路径/命令/中英混排/短句一律不开。
//
// 为什么钉：关掉闸门时精确集从 638 掉到 446（−192）—— 这条通道的价值全在"只对哪一类查询生效"。
func TestChineseProseQuery(t *testing.T) {
	on := []string{
		"当初为什么把那个上下文库服务下线了",
		"那次重构是怎么排的优先级",
		"上次那个构建失败的根因是什么",
	}
	for _, q := range on {
		if !chineseProseQuery(q) {
			t.Fatalf("应启用：%q", q)
		}
	}
	off := []string{
		"",                                 // 空
		"/Users/x/Documents/Working/mnemo", // 路径
		"go test ./internal/retrieve",      // 命令
		"MNEMO_PRIOR_TITLE_LANE 怎么用",       // 带下划线/英文标识符
		"为什么 sync 会失败",                     // 中英混排（ASCII 3 个）
		"怎么办",                              // 短句（<8 字）
		"recall --json 输出里为什么没有 hits", // 命令形状
	}
	for _, q := range off {
		if chineseProseQuery(q) {
			t.Fatalf("不该启用：%q", q)
		}
	}
}

// TestRerankByTitleLaneKeepsPseudoIDs 重排只动真会话：笔记/页/文档的位置一个不动。
//
// 为什么钉：第一版把 note: 也卷进重排，notes-20 立刻 10→8 @1。
func TestRerankByTitleLaneKeepsPseudoIDs(t *testing.T) {
	sids := []string{"note:1", "s-a", "s-b", "page:2", "s-c"}
	// 只让标题通道对 s-c 有话说：RRF 是加性的，两条列表都命中时名次谁高要看合计，
	// 这里只想验证"伪 id 不动位 + 会话槽位内部会重排"。
	lane := map[string]int{"s-c": 1}
	got := rerankByTitleLane(sids, lane, len(sids), 1.0)

	if got[0] != "note:1" || got[3] != "page:2" {
		t.Fatalf("伪 id 不该动位：%v", got)
	}
	// 会话槽位（1/2/4）里，s-c 应排到最前
	if got[1] != "s-c" {
		t.Fatalf("标题通道最强的应排到会话第一位：%v", got)
	}
	// 集合不变（只是顺序变）
	seen := map[string]bool{}
	for _, s := range got {
		seen[s] = true
	}
	for _, s := range sids {
		if !seen[s] {
			t.Fatalf("重排丢了 %q：%v", s, got)
		}
	}
}

// TestRerankNoLaneHitsUnchanged 通道一条都没命中时顺序原样返回（不能凭空造分）。
func TestRerankNoLaneHitsUnchanged(t *testing.T) {
	sids := []string{"a", "b", "c", "d"}
	got := rerankByTitleLane(sids, map[string]int{}, 20, 1.0)
	for i := range sids {
		if got[i] != sids[i] {
			t.Fatalf("不该改变顺序：%v → %v", sids, got)
		}
	}
}
