package store

import (
	"math"
	"strings"
	"testing"
)

// TestVectorsRoundTrip 向量层的核心约定：
// 1) 整表替换（重建不会残留旧会话）；2) 读回时行向量已归一化（召回侧只做点积）；
// 3) 同一会话多段按最大余弦（max-pool）代表会话；
// 4) 换模型/维度不一致必须报错，而不是拿两套空间的向量算了余弦还说"有点像"。
func TestVectorsRoundTrip(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	mustSession(t, db, "s2")

	if segs, dim, model, err := db.VectorCounts(); err != nil || segs != 0 {
		t.Fatalf("空表应为 0 段: n=%d dim=%d model=%q err=%v", segs, dim, model, err)
	}

	rows := []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{3, 4, 0}}, // 未归一化：读回应变单位向量
		{SessionID: "s1", Seg: "ask", Vec: []float32{0, 0, 5}},   // 与查询正交
		{SessionID: "s2", Seg: "title", Vec: []float32{0, 1, 0}},
	}
	if err := db.SaveVectors("test-model", rows); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveVectors("test-model", rows); err != nil {
		t.Fatalf("重复保存应整表替换而不是冲突: %v", err)
	}

	segs, dim, model, err := db.VectorCounts()
	if err != nil {
		t.Fatal(err)
	}
	if segs != 3 || dim != 3 || model != "test-model" {
		t.Fatalf("计数不对: segs=%d dim=%d model=%q", segs, dim, model)
	}

	set, builtWith, err := db.LoadVectors(0)
	if err != nil {
		t.Fatal(err)
	}
	if set.N() != 3 || set.K != 3 || builtWith != "test-model" {
		t.Fatalf("读回不对: N=%d K=%d model=%q", set.N(), set.K, builtWith)
	}
	// s1/title 的 (3,4,0) → (0.6,0.8,0)。行顺序不保证，按 (id,seg) 取。
	vecOf := func(id, seg string) []float32 {
		for i := range set.IDs {
			if set.IDs[i] == id && set.Segs[i] == seg {
				return set.Vecs[i*set.K : (i+1)*set.K]
			}
		}
		t.Fatalf("没找到 %s/%s", id, seg)
		return nil
	}
	for i, want := range []float32{0.6, 0.8, 0} {
		if got := vecOf("s1", "title")[i]; math.Abs(float64(got-want)) > 1e-6 {
			t.Fatalf("title 第 %d 个分量 = %v, 期望 %v", i, got, want)
		}
	}
	if got := vecOf("s1", "ask"); math.Abs(float64(got[2])-1) > 1e-6 {
		t.Fatalf("ask 段未归一化: %v", got)
	}

	// max-pool：查询指向 s1 的 title 方向 → s1 排第一且相似度 1；s2 为 0.8
	top := set.TopSessions([]float32{0.6, 0.8, 0}, 0, 0)
	if len(top) != 2 || top[0].ID != "s1" || math.Abs(top[0].Score-1) > 1e-6 {
		t.Fatalf("max-pool 结果不对: %+v", top)
	}
	if math.Abs(top[1].Score-0.8) > 1e-6 {
		t.Fatalf("s2 余弦应为 0.8: %+v", top[1])
	}
	// 阈值与截断
	if got := set.TopSessions([]float32{0.6, 0.8, 0}, 0.9, 0); len(got) != 1 {
		t.Fatalf("min 阈值没生效: %+v", got)
	}
	if got := set.TopSessions([]float32{0.6, 0.8, 0}, 0, 1); len(got) != 1 {
		t.Fatalf("top 截断没生效: %+v", got)
	}
	if got := set.TopSessions([]float32{0.6, 0.8}, 0, 0); got != nil {
		t.Fatalf("维度不符应返回 nil: %+v", got)
	}

	// 覆盖率按会话算（s1 有 2 段，仍只算 1 个会话）与时间戳
	with, total, err := db.VectorCoverage()
	if err != nil || with != 2 || total != 2 {
		t.Fatalf("覆盖 = %d/%d, err=%v", with, total, err)
	}
	if ts, err := db.VectorBuiltAt(); err != nil || ts <= 0 {
		t.Fatalf("built_at = %d, err=%v", ts, err)
	}

	// maxDocs 截断（按行）
	if set2, _, err := db.LoadVectors(1); err != nil || set2.N() != 1 {
		t.Fatalf("maxDocs=1 应只加载 1 行: %v, %v", set2, err)
	}

	// 维度不一致（换过模型）必须报错
	if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES ('s2','answer','other-model',2,?,1)`, make([]byte, 8)); err == nil {
		if _, _, err := db.LoadVectors(0); err == nil {
			t.Fatal("维度不一致时 LoadVectors 应报错")
		} else if !strings.Contains(err.Error(), "维度") {
			t.Fatalf("错误信息应说明维度问题: %v", err)
		}
	}

	// 参数校验：同一批里维度不一致要报错
	if err := db.SaveVectors("m", []VectorRow{{SessionID: "s1", Seg: "a", Vec: []float32{1}}, {SessionID: "s1", Seg: "b", Vec: []float32{1, 2}}}); err == nil {
		t.Fatal("维度不一致应报错")
	}
}

// TestLoadVectorsByBytes 按字节封顶而不是按行数：行数上限会随维度漂移
// （1024 维时"20 万行"= 800 MB，直接顶穿 96 MiB 常驻预算）。
func TestLoadVectorsByBytes(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	rows := []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{1, 0, 0, 0}}, // 4 维 = 16 字节/行
		{SessionID: "s1", Seg: "ask", Vec: []float32{0, 1, 0, 0}},
		{SessionID: "s1", Seg: "answer", Vec: []float32{0, 0, 1, 0}},
	}
	if err := db.SaveVectors("m", rows); err != nil {
		t.Fatal(err)
	}
	set, model, err := db.LoadVectorsByBytes(0)
	if err != nil || set.N() != 3 || model != "m" {
		t.Fatalf("不限额应全量加载: N=%d model=%q err=%v", set.N(), model, err)
	}
	set2, _, err := db.LoadVectorsByBytes(32) // 32 / 16 = 2 行
	if err != nil {
		t.Fatal(err)
	}
	if set2.N() != 2 || len(set2.Vecs) != 2*4 {
		t.Fatalf("字节封顶没生效: N=%d vecs=%d", set2.N(), len(set2.Vecs))
	}
	if set2.K != 4 {
		t.Fatalf("维度丢了: K=%d", set2.K)
	}
}

// TestSaveVectorsPartialKeepsOthers 部分构建（--limit N）不能整表替换：
// 实测 `vector build --limit 1` 会把其余 479 个会话的向量静默清掉。
func TestSaveVectorsPartialKeepsOthers(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	mustSession(t, db, "s2")
	all := []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{1, 0}},
		{SessionID: "s2", Seg: "title", Vec: []float32{0, 1}},
	}
	if err := db.SaveVectors("m", all); err != nil {
		t.Fatal(err)
	}
	// 只重建 s1
	if err := db.SaveVectorsPartial("m", []VectorRow{{SessionID: "s1", Seg: "title", Vec: []float32{0.5, 0.5}}}, true); err != nil {
		t.Fatal(err)
	}
	set, _, err := db.LoadVectors(0)
	if err != nil {
		t.Fatal(err)
	}
	if set.N() != 2 {
		t.Fatalf("部分构建把别的会话向量弄丢了: N=%d（期望 2 段）", set.N())
	}
	// 全量构建仍然整表替换
	if err := db.SaveVectors("m", []VectorRow{{SessionID: "s2", Seg: "title", Vec: []float32{0, 1}}}); err != nil {
		t.Fatal(err)
	}
	if set, _, _ := db.LoadVectors(0); set.N() != 1 {
		t.Fatalf("全量构建应整表替换，实际 N=%d", set.N())
	}
}

// TestSessionsNeedingVectors 增量刷新要认三种"该重建"的情况：
// 没有向量 / 向量是别的模型建的 / 会话在向量建好之后又长长了。
func TestSessionsNeedingVectors(t *testing.T) {
	db := openTest(t)
	for _, id := range []string{"s1", "s2", "s3"} {
		mustSession(t, db, id)
	}
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 1, TS: 100, Role: "user", Kind: "turn", Text: "a"}}); err != nil {
		t.Fatal(err)
	}
	// s1 有向量（正常）；s2 有向量但模型不同；s3 没有
	if err := db.SaveVectors("m", []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{1, 0}},
		{SessionID: "s2", Seg: "title", Vec: []float32{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE session_vectors SET model = 'old' WHERE session_id = 's2'`); err != nil {
		t.Fatal(err)
	}
	need, err := db.SessionsNeedingVectors("m", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, id := range need {
		got[id] = true
	}
	if got["s1"] || !got["s2"] || !got["s3"] {
		t.Fatalf("增量集合不对: %v（s1 不该重建，s2/s3 该）", need)
	}
	// 会话在向量建好之后又长了 → 也要重建
	if _, err := db.InsertEvents([]EventRow{{SessionID: "s1", TurnIdx: 2, TS: NowMS() + 1000, Role: "user", Kind: "turn", Text: "b"}}); err != nil {
		t.Fatal(err)
	}
	if need, _ := db.SessionsNeedingVectors("m", 0); len(need) != 3 {
		t.Fatalf("会话变长后 s1 也该重建: %v", need)
	}
	if need, _ := db.SessionsNeedingVectors("m", 1); len(need) != 1 {
		t.Fatalf("limit 没生效: %v", need)
	}
}
