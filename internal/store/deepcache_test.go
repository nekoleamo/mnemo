package store

import (
	"path/filepath"
	"testing"
)

func openDeepTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestDeepCacheRoundTrip 写读一致性 + **键不匹配必须 miss**。
//
// 第二条是这张表的全部价值所在：查询相同但候选集变了（库增量索引过），
// 旧排名对新候选不成立 —— 那时宁可不命中，也不能拿错排名冒充真结果。
func TestDeepCacheRoundTrip(t *testing.T) {
	db := openDeepTestDB(t)
	if err := db.PutDeepCache(DeepCacheEntry{
		QHash: "q1", CandHash: "c1", QNorm: "沙箱 构建", Ranked: []string{"s2", "s1"}, Model: "fake",
	}); err != nil {
		t.Fatal(err)
	}
	e, ok, err := db.GetDeepCache("q1", "c1")
	if err != nil || !ok {
		t.Fatalf("应命中：ok=%v err=%v", ok, err)
	}
	if len(e.Ranked) != 2 || e.Ranked[0] != "s2" {
		t.Fatalf("排名读回不对：%+v", e.Ranked)
	}
	if _, ok, _ := db.GetDeepCache("q1", "c2"); ok {
		t.Fatal("候选集 hash 不同时必须 miss")
	}
	if _, ok, _ := db.GetDeepCache("q2", "c1"); ok {
		t.Fatal("查询 hash 不同时必须 miss")
	}
	// 同键覆盖
	if err := db.PutDeepCache(DeepCacheEntry{QHash: "q1", CandHash: "c1", Ranked: []string{"s1", "s2"}}); err != nil {
		t.Fatal(err)
	}
	e, _, _ = db.GetDeepCache("q1", "c1")
	if e.Ranked[0] != "s1" {
		t.Fatalf("同键应覆盖：%+v", e.Ranked)
	}
	n, lastAt, err := db.DeepCacheStats()
	if err != nil || n != 1 || lastAt == 0 {
		t.Fatalf("stats 不对：n=%d lastAt=%d err=%v", n, lastAt, err)
	}
}

// TestPruneDeepCache 按龄删：只删老的，别把刚建的也一起扫掉。
func TestPruneDeepCache(t *testing.T) {
	db := openDeepTestDB(t)
	if err := db.PutDeepCache(DeepCacheEntry{QHash: "old", CandHash: "c", Ranked: []string{"a"}, BuiltAt: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutDeepCache(DeepCacheEntry{QHash: "new", CandHash: "c", Ranked: []string{"a"}, BuiltAt: 9000}); err != nil {
		t.Fatal(err)
	}
	rm, err := db.PruneDeepCache(5000)
	if err != nil || rm != 1 {
		t.Fatalf("应删 1 条：rm=%d err=%v", rm, err)
	}
	if _, ok, _ := db.GetDeepCache("new", "c"); !ok {
		t.Fatal("新的那条不该被删")
	}
}

// TestFrequentQueries 聚合按**归一化**合并（空白/大小写不同算同一条）。
//
// 否则"沙箱 构建"与"沙箱构建"会分成两条，缓存命中率凭空掉一半。
func TestFrequentQueries(t *testing.T) {
	db := openDeepTestDB(t)
	// 前两条是同一个查询（只差连续空白/尾空白）；第三条是**不同的**查询（少一个空格），
	// 第四条只出现一次。压空白只解决连续空白，不吞掉词间空格 —— 那会让英文查询变成另一句话。
	for _, q := range []string{"沙箱 构建失败", "沙箱  构建失败 ", "沙箱构建失败", "另一个问题"} {
		if err := db.LogQuery(QueryLogRow{Mode: "recall", Q: q, ResultN: 2}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.FrequentQueries(2, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("归一化后应只剩一条 ≥2 次的查询：%+v", got)
	}
	if got[0].N != 2 {
		t.Fatalf("连续空白应合并成 2 次，得到 %d（%+v）", got[0].N, got[0])
	}
	if all, _ := db.FrequentQueries(1, 10, 0); len(all) != 3 {
		t.Fatalf("minHits=1 时应三条（两组合并 + 无空格那条 + 另一条）：%+v", all)
	}
}

// TestFrequentQueriesIgnoresDocSurface doc/ent 的查询不能喂给深挖缓存。
//
// 为什么：`FrequentQueries` 的输出是"值得离线深挖哪句查询"，而深挖是拿**会话记忆**去答的。
// 文档层的问题（"向量超时怎么配"）混进来会得到一份答非所问的会话摘要 ——
// 而且 A0 之后 doc find 每次都记账，不滤就会天天往里灌。
func TestFrequentQueriesIgnoresDocSurface(t *testing.T) {
	db := openDeepTestDB(t)
	for i := 0; i < 3; i++ {
		if err := db.LogQuery(QueryLogRow{Mode: "doc", Q: "向量超时怎么配", ResultN: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.LogQuery(QueryLogRow{Mode: "ent", Q: "18201", ResultN: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.LogQuery(QueryLogRow{Mode: "recall", Q: "召回怎么调权重", ResultN: 3}); err != nil {
		t.Fatal(err)
	}
	got, err := db.FrequentQueries(1, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Q != "召回怎么调权重" {
		t.Fatalf("只该剩下会话召回那一条，得到 %+v", got)
	}
}
