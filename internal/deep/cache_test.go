package deep

import (
	"testing"

	"github.com/nekoleamo/mnemo/internal/retrieve"
)

func hits(ids ...string) []retrieve.Hit {
	out := make([]retrieve.Hit, 0, len(ids))
	for _, id := range ids {
		out = append(out, retrieve.Hit{SessionID: id})
	}
	return out
}

func ids(hs []retrieve.Hit) []string {
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.SessionID)
	}
	return out
}

// TestQHashNormalized 同一查询的不同写法必须同 hash（否则缓存命中率凭空掉）。
func TestQHashNormalized(t *testing.T) {
	a := QHash("沙箱 构建失败")
	b := QHash("  沙箱   构建失败  ")
	c := QHash("沙箱构建失败") // 少一个空格：是**另一个**查询，故意不同
	if a != b {
		t.Fatalf("连续空白/尾空白应归一化：%s vs %s", a, b)
	}
	if a == c {
		t.Fatal("词间空格不同不该合并（那是另一个查询）")
	}
	if QHash("GO BUILD") != QHash("go build") {
		t.Fatal("大小写应归一化")
	}
}

// TestCandHashOrderSensitive 候选顺序变了就换 hash —— 顺序是深挖的输入之一。
func TestCandHashOrderSensitive(t *testing.T) {
	if CandHash(hits("a", "b")) == CandHash(hits("b", "a")) {
		t.Fatal("顺序不同必须换 hash（否则用旧排名解释新输入）")
	}
	same := CandHash([]retrieve.Hit{{SessionID: "a"}, {SessionID: "b"}})
	if CandHash(hits("a", "b")) != same {
		t.Fatal("同输入必须同 hash")
	}
	if CandHash(nil) != "" {
		t.Fatal("空候选应返回空串（调用方据此不写缓存）")
	}
}

// TestApplyRanked 按缓存重排时**长度不变**，两种偏差都要兜住。
func TestApplyRanked(t *testing.T) {
	// 正常：完全重排
	got := ids(ApplyRanked(hits("a", "b", "c"), []string{"c", "a", "b"}))
	if len(got) != 3 || got[0] != "c" || got[2] != "b" {
		t.Fatalf("重排不对：%v", got)
	}
	// ranked 少一条（缓存只记了部分）：剩下的按原顺序接尾
	got = ids(ApplyRanked(hits("a", "b", "c"), []string{"b"}))
	if len(got) != 3 || got[0] != "b" || got[1] != "a" || got[2] != "c" {
		t.Fatalf("缺项应接尾且不丢：%v", got)
	}
	// ranked 里有已不存在的会话 + 重复 id：都不该让长度变化
	got = ids(ApplyRanked(hits("a", "b"), []string{"zzz", "b", "b"}))
	if len(got) != 2 || got[0] != "b" || got[1] != "a" {
		t.Fatalf("坏 ranked 不应改变长度：%v", got)
	}
	// 空 ranked：原样返回
	got = ids(ApplyRanked(hits("a", "b"), nil))
	if len(got) != 2 || got[0] != "a" {
		t.Fatalf("空 ranked 应原样返回：%v", got)
	}
}
