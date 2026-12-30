package store

import (
	"math"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/vecmath"
)

// TestVectorsRoundTrip 向量层的核心约定：
// 1) 整表替换（重建不会残留旧会话）；2) 写路径落盘 int8（length(vec) = dim+4）；
// 3) 读回的是归一化后的方向（召回侧只做点积），精度偏差 < 2%；
// 4) 同一会话多段按最大余弦（max-pool）代表会话；
// 5) 同一批里维度不一致必须报错。
func TestVectorsRoundTrip(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	mustSession(t, db, "s2")

	if segs, dim, model, err := db.VectorCounts(); err != nil || segs != 0 {
		t.Fatalf("空表应为 0 段: n=%d dim=%d model=%q err=%v", segs, dim, model, err)
	}

	rows := []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{3, 4, 0}}, // 未归一化：读回应是 (0.6,0.8,0)
		{SessionID: "s1", Seg: "ask", Vec: []float32{0, 0, 5}},   // 与查询正交
		{SessionID: "s2", Seg: "title", Vec: []float32{0, 1, 0}},
	}
	if err := db.SaveVectors("test-model", rows); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveVectors("test-model", rows); err != nil {
		t.Fatalf("重复保存应整表替换而不是冲突: %v", err)
	}

	// 落盘形态：int8 × scale = [4B scale][dim B int8]，length(vec) = dim+4（SQL 验证）
	var blens []int
	qr, err := db.R().Query(`SELECT LENGTH(vec), dim FROM session_vectors`)
	if err != nil {
		t.Fatal(err)
	}
	for qr.Next() {
		var l, d int
		if err := qr.Scan(&l, &d); err != nil {
			t.Fatal(err)
		}
		if l != d+4 {
			t.Fatalf("落盘应为 int8（dim+4 字节）：length=%d dim=%d", l, d)
		}
		blens = append(blens, l)
	}
	qr.Close()
	if len(blens) != 3 {
		t.Fatalf("应有 3 段落盘，实际 %d", len(blens))
	}
	if n8, nf32, other, err := db.VectorForms(); err != nil || n8 != 3 || nf32 != 0 || other != 0 {
		t.Fatalf("形态统计不对: int8=%d f32=%d other=%d err=%v", n8, nf32, other, err)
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
	// s1/title 的 (3,4,0) → (0.6,0.8,0)（int8 量化：每分量误差 ≤ 0.4%，这里给 2% 余量）
	dotOf := func(id, seg string, q []float32) float64 {
		for i := range set.IDs {
			if set.IDs[i] == id && set.Segs[i] == seg {
				if set.Norms[i] == 0 {
					return 0
				}
				return int8Dot(q, set.Data[i]) / float64(set.Norms[i])
			}
		}
		t.Fatalf("没找到 %s/%s", id, seg)
		return 0
	}
	if c := dotOf("s1", "title", []float32{0.6, 0.8, 0}); math.Abs(c-1) > 0.02 {
		t.Fatalf("s1/title 方向偏差过大（余弦 %v，期望 ≈1）", c)
	}
	if c := dotOf("s1", "ask", []float32{0, 0, 1}); math.Abs(c-1) > 0.02 {
		t.Fatalf("s1/ask 段未归一化/方向错了（余弦 %v）", c)
	}

	// max-pool：查询指向 s1 的 title 方向 → s1 排第一且相似度 ≈1；s2 为 ≈0.8
	top := set.TopSessions([]float32{0.6, 0.8, 0}, 0, 0)
	if len(top) != 2 || top[0].ID != "s1" || math.Abs(top[0].Score-1) > 0.02 {
		t.Fatalf("max-pool 结果不对: %+v", top)
	}
	if math.Abs(top[1].Score-0.8) > 0.02 {
		t.Fatalf("s2 余弦应 ≈0.8: %+v", top[1])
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

	// 维度不一致（库里混了别维度的行）必须报错
	if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES ('s2','answer','test-model',2,?,1)`, make([]byte, 2+4)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.LoadVectors(0); err == nil {
		t.Fatal("维度不一致时 LoadVectors 应报错")
	} else if !strings.Contains(err.Error(), "维度") {
		t.Fatalf("错误信息应说明维度问题: %v", err)
	}

	// 参数校验：同一批里维度不一致要报错
	if err := db.SaveVectors("m", []VectorRow{{SessionID: "s1", Seg: "a", Vec: []float32{1}}, {SessionID: "s1", Seg: "b", Vec: []float32{1, 2}}}); err == nil {
		t.Fatal("维度不一致应报错")
	}
}

// int8Dot 测试内用的整数点积（与 vecmath.Int8Dot 同式，避免测试依赖被测实现的精度断言）。
func int8Dot(q []float32, body []byte) float64 {
	var dot float64
	for i, b := range body {
		dot += float64(q[i]) * float64(int8(b))
	}
	return dot
}

// TestLoadVectorsMixedModel 同维度不同模型（换 4B 的过渡态）不能静默混算：
// maintain 的自动增量重建必然经过这个中间态，此时 vector 路必须整条关掉（返回错误）。
func TestLoadVectorsMixedModel(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	mustSession(t, db, "s2")
	if err := db.SaveVectors("old-model", []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{1, 0}},
		{SessionID: "s2", Seg: "title", Vec: []float32{0, 1}},
	}); err != nil {
		t.Fatal(err)
	}
	// 增量重建只把 s1 换成新模型 → 同维度（2）两个模型混在一张表里
	if err := db.SaveVectorsPartial("new-model", []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{1, 0}},
	}, true); err != nil {
		t.Fatal(err)
	}
	models, err := db.VectorModels()
	if err != nil || len(models) != 2 {
		t.Fatalf("应看到两个模型: %+v err=%v", models, err)
	}
	if _, _, err := db.LoadVectors(0); err == nil || !strings.Contains(err.Error(), "混着") {
		t.Fatalf("混合模型 LoadVectors 应报明确错误，实际: %v", err)
	} else if !strings.Contains(err.Error(), "vector build --rebuild") {
		t.Fatalf("错误信息应给出重建命令: %v", err)
	}
	if _, _, err := db.LoadVectorsByBytes(0); err == nil {
		t.Fatal("混合模型 LoadVectorsByBytes 也应报错（整条向量路关掉）")
	}
}

// TestLoadVectorsByBytes 按字节封顶而不是按行数：超预算时**按会话新旧保留最新**，
// 且以会话为单位整段保留（不许把同一会话的段截一半）。
func TestLoadVectorsByBytes(t *testing.T) {
	db := openTest(t)
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp/x"}); err != nil {
		t.Fatal(err)
	}
	// s1 旧、s2 新；int8 落盘每段 = dim+4 = 8 字节 → s1 三段 24 B、s2 两段 16 B、合计 40 B
	for _, s := range []SessionRow{
		{ID: "s1", SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: 100},
		{ID: "s2", SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: 200},
	} {
		if err := db.UpsertSession(s); err != nil {
			t.Fatal(err)
		}
	}
	rows := []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{1, 0, 0, 0}},
		{SessionID: "s1", Seg: "ask", Vec: []float32{0, 1, 0, 0}},
		{SessionID: "s1", Seg: "answer", Vec: []float32{0, 0, 1, 0}},
		{SessionID: "s2", Seg: "title", Vec: []float32{0, 0, 0, 1}},
		{SessionID: "s2", Seg: "ask", Vec: []float32{1, 1, 0, 0}},
	}
	if err := db.SaveVectors("m", rows); err != nil {
		t.Fatal(err)
	}

	set, model, err := db.LoadVectorsByBytes(0)
	if err != nil || set.N() != 5 || model != "m" {
		t.Fatalf("不限额应全量加载: N=%d model=%q err=%v", set.N(), model, err)
	}

	// 预算 39 字节：装得下 s2（16 B），装不下 s1（24 B，16+24=40 > 39）→ 丢最旧会话 s1 的 3 段
	plan, err := db.VectorBudgetPlan(39)
	if err != nil {
		t.Fatal(err)
	}
	if plan.KeptRows != 2 || plan.KeptSessions != 1 || plan.DroppedRows != 3 || plan.DroppedSessions != 1 {
		t.Fatalf("预算判定不对: %+v", plan)
	}
	set2, _, err := db.LoadVectorsByBytes(39)
	if err != nil {
		t.Fatal(err)
	}
	if set2.N() != 2 || set2.K != 4 {
		t.Fatalf("被截的应是 3 段、剩 2 段（s2 整会话）: N=%d K=%d", set2.N(), set2.K)
	}
	// s2 的两段都在（整会话保留），s1 一段都不剩
	segs := map[string]bool{}
	for i, id := range set2.IDs {
		if id != "s2" {
			t.Fatalf("被截掉的应是最旧会话 s1，实际留下 %s/%s", id, set2.Segs[i])
		}
		segs[set2.Segs[i]] = true
	}
	if !segs["title"] || !segs["ask"] || len(segs) != 2 {
		t.Fatalf("s2 应整会话保留（title+ask），实际 %v", segs)
	}

	// 预算刚好 40：全装下
	if p, err := db.VectorBudgetPlan(40); err != nil || p.DroppedSessions != 0 || p.KeptRows != 5 {
		t.Fatalf("预算 40 应全装下: %+v err=%v", p, err)
	}
}

// TestVectorBudgetPlanCountsLegacyF32Bytes 过渡期混存（int8 新行 + 旧 f32 行）：
// 预算按落盘 blob 的实际字节算（旧 f32 段 = 4*dim，不是 dim+4）
// （VectorBudgetPlan 文档承诺的口径，2026-12-30 审查 low）。
func TestVectorBudgetPlanCountsLegacyF32Bytes(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	mustSession(t, db, "s2")
	if _, err := db.W().Exec(`UPDATE sessions SET started_at = 100 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE sessions SET started_at = 200 WHERE id = 's2'`); err != nil {
		t.Fatal(err)
	}
	rows := []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{1, 0, 0, 0}},
		{SessionID: "s2", Seg: "title", Vec: []float32{0, 1, 0, 0}},
	}
	if err := db.SaveVectors("m", rows); err != nil {
		t.Fatal(err)
	}
	// 把 s1 的那段改写成旧 f32 落盘形态（dim=4 → 4*dim = 16 B；int8 是 dim+4 = 8 B）
	if _, err := db.W().Exec(`UPDATE session_vectors SET vec = ? WHERE session_id = 's1'`,
		vecmath.EncodeVec([]float32{1, 0, 0, 0})); err != nil {
		t.Fatal(err)
	}
	plan, err := db.VectorBudgetPlan(0)
	if err != nil {
		t.Fatal(err)
	}
	if plan.TotalBytes != 16+8 || plan.KeptBytes != 16+8 || plan.KeptRows != 2 {
		t.Fatalf("旧 f32 段应按 4*dim=16 字节计入预算（int8 = 8）：%+v", plan)
	}
	// 预算 23：装得下 s2（8 B）、装不下 s1（16 B）→ 整会话丢 s1
	plan, err = db.VectorBudgetPlan(23)
	if err != nil {
		t.Fatal(err)
	}
	if plan.KeptSessions != 1 || plan.KeptRows != 1 || plan.DroppedSessions != 1 || plan.TotalBytes != 24 {
		t.Fatalf("预算应按实际字节截断：%+v", plan)
	}
}

// TestLoadVectorsRowDimMismatch 读路径对“表内维度不一致 / 行体长度异常”都要报错：
// 表头维度由 sessionVecHeader 先行校验（混维度报“混着 N 种维度”），扫描时每行再按 dim
// 复核一次并校验 blob 长度（TOCTOU：扫描窗口里表被改写时不越界 panic、不静默算错）。
func TestLoadVectorsRowDimMismatch(t *testing.T) {
	for _, name := range []string{"LoadVectors", "LoadVectorsByBytes"} {
		load := func(db *DB) error {
			var err error
			if name == "LoadVectors" {
				_, _, err = db.LoadVectors(0)
			} else {
				_, _, err = db.LoadVectorsByBytes(0)
			}
			return err
		}
		t.Run(name+"/混维度", func(t *testing.T) {
			db := openTest(t)
			mustSession(t, db, "s1")
			mustSession(t, db, "s2")
			if err := db.SaveVectors("m", []VectorRow{
				{SessionID: "s1", Seg: "title", Vec: []float32{1, 0, 0, 0}},
			}); err != nil {
				t.Fatal(err)
			}
			// 表头维度 4，再塞一行 dim=2（body 长度 dim+4=6）
			if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at) VALUES ('s2','title','m',2,?,0)`,
				[]byte{0, 0, 0, 0, 127, 127}); err != nil {
				t.Fatal(err)
			}
			if err := load(db); err == nil || !strings.Contains(err.Error(), "混着") {
				t.Fatalf("%s 遇到混维度应报错，实际: %v", name, err)
			}
		})
		t.Run(name+"/行体长度异常", func(t *testing.T) {
			db := openTest(t)
			mustSession(t, db, "s1")
			mustSession(t, db, "s2")
			if err := db.SaveVectors("m", []VectorRow{
				{SessionID: "s1", Seg: "title", Vec: []float32{1, 0, 0, 0}},
			}); err != nil {
				t.Fatal(err)
			}
			// dim 列与表头一致（4），但 vec 只有 5 字节：既不是 dim+4=8 也不是 4*dim=16
			if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at) VALUES ('s2','title','m',4,?,0)`,
				[]byte{0, 0, 0, 0, 127}); err != nil {
				t.Fatal(err)
			}
			if err := load(db); err == nil || !strings.Contains(err.Error(), "既不是 int8") {
				t.Fatalf("%s 遇到行体长度异常应报错，实际: %v", name, err)
			}
		})
	}
}

// TestLoadVectorsLegacyF32Rows 旧库 f32 行（4*dim 字节）必须能读（DecodeVec 只认 4*k、不认 int8，
// 读路径要按长度区分两种形态）：读不变（余弦正确），写变（新行落 int8）。
func TestLoadVectorsLegacyF32Rows(t *testing.T) {
	db := openTest(t)
	mustSession(t, db, "s1")
	// 直接插一行旧 f32 形态：2 维 = 8 字节，(3,4) → 单位向量 (0.6,0.8)
	f32 := make([]byte, 8)
	putF32 := func(off int, v float32) {
		u := math.Float32bits(v)
		f32[off], f32[off+1], f32[off+2], f32[off+3] = byte(u), byte(u>>8), byte(u>>16), byte(u>>24)
	}
	putF32(0, 3)
	putF32(4, 4)
	if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES ('s1','title','legacy-model',2,?,1)`, f32); err != nil {
		t.Fatal(err)
	}
	if n8, nf32, other, err := db.VectorForms(); err != nil || n8 != 0 || nf32 != 1 || other != 0 {
		t.Fatalf("旧 f32 行应被认成 f32 形态: int8=%d f32=%d other=%d err=%v", n8, nf32, other, err)
	}
	set, model, err := db.LoadVectors(0)
	if err != nil {
		t.Fatalf("旧 f32 行必须能读: %v", err)
	}
	if model != "legacy-model" || set.N() != 1 || set.K != 2 {
		t.Fatalf("读回不对: model=%q N=%d K=%d", model, set.N(), set.K)
	}
	top := set.TopSessions([]float32{0.6, 0.8}, 0, 0)
	if len(top) != 1 || math.Abs(top[0].Score-1) > 0.02 {
		t.Fatalf("旧 f32 行的余弦应 ≈1（进内存折成 int8，偏差 <2%%）: %+v", top)
	}
	// 写变：同一会话重建后落盘是 int8
	if err := db.SaveVectorsPartial("legacy-model", []VectorRow{
		{SessionID: "s1", Seg: "title", Vec: []float32{3, 4}},
	}, true); err != nil {
		t.Fatal(err)
	}
	if n8, nf32, _, err := db.VectorForms(); err != nil || n8 != 1 || nf32 != 0 {
		t.Fatalf("重建后应转成 int8: int8=%d f32=%d err=%v", n8, nf32, err)
	}
	// 长度既不是 dim+4 也不是 4*dim 的坏行必须报错（不静默当零向量）
	if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES ('s1','ask','legacy-model',2,?,1)`, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.LoadVectors(0); err == nil || !strings.Contains(err.Error(), "既不是 int8") {
		t.Fatalf("坏行应报错并说明长度: %v", err)
	}
}

// TestSaveVectorsPartialKeepsOthers 部分构建（--limit N / 增量只补几个会话）不能整表替换：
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
