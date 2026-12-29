package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// doctor 会话向量层（vectorLayerCheck / derivedGapCheck）的静默降级告警回归用例。
//
// 这一层的四条告警（混模型 / 模型配置不符 / 旧 f32 段 / 超 64 MB 预算）外加「同模型混维度」
// 都属「召回悄悄变差、不报错」型缺陷 —— 只要告警判据一偏（例如 base/混维度误报全绿），
// 体检就失去提前发现的价值，所以每条分支都要钉住：doctor 非零退出 + 输出含告警文本。

// vectorDoctorFixture 建临时库并返回 fixture 会话 id（fixtureDB 里只有一个会话）。
func vectorDoctorFixture(t *testing.T) (string, *store.DB, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MNEMO_AUTODETECT", "0")
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	// vector-embed 能力总开关：外部环境（如做消融时设的 MNEMO_CAP_VECTOR_EMBED=0）会把 pro 档的
	// 向量路关掉，doctor 告警与 bench 归因全部静默消失——不隔离就会假失败（或假绿）。
	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "1")
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var sid string
	if err := db.R().QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return dbPath, db, sid
}

// setProVectorTier 把临时库切到 pro 档 + 一个能探活成功的假 embedding 服务（/v1/models 200），
// 并把 embed_model 设为给定值：这样 doctor 的非零退出只可能来自被测的向量层告警。
func setProVectorTier(t *testing.T, db *store.DB, model string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	for k, v := range map[string]string{"tier": "pro", "embed_url": srv.URL, "embed_model": model} {
		if err := db.MetaSet(k, v); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
}

// addVectorSession 造第二个会话（有时间戳，预算按新旧截断会用到）。
func addVectorSession(t *testing.T, db *store.DB, id string, startedAt int64) {
	t.Helper()
	if err := db.UpsertSession(store.SessionRow{
		ID: id, SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: startedAt,
	}); err != nil {
		t.Fatal(err)
	}
}

func mustSaveVectors(t *testing.T, db *store.DB, model string, rows []store.VectorRow) {
	t.Helper()
	if err := db.SaveVectors(model, rows); err != nil {
		t.Fatal(err)
	}
}

func mustSaveVectorsPartial(t *testing.T, db *store.DB, model string, rows []store.VectorRow) {
	t.Helper()
	if err := db.SaveVectorsPartial(model, rows, true); err != nil {
		t.Fatal(err)
	}
}

// TestBenchResultEmbedModelRoundTrip bench_results 的 embed_model 接线：写入取当前配置口径
// （ResolveEmbed 同源：env > meta）、读回带出，且与 db_snapshot 一起构成代次键。
func TestBenchResultEmbedModelRoundTrip(t *testing.T) {
	_, db, _ := vectorDoctorFixture(t)
	t.Setenv("MNEMO_EMBED_MODEL", "")
	if err := db.MetaSet("embed_model", "Qwen3-Embedding-0.6B"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	prov := store.BenchProvenance{Version: "v1", Commit: "abc", Snapshot: "/tmp/snap.db"}
	if err := db.SaveBenchResults("/tmp/set.jsonl", "pro", "", []store.BenchResult{{Kind: "合计", N: 10, Hit1: 9}}, 5, prov); err != nil {
		db.Close()
		t.Fatal(err)
	}
	var has int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('bench_results') WHERE name = 'embed_model'`).Scan(&has); err != nil || has != 1 {
		db.Close()
		t.Fatalf("写入后 bench_results 应含 embed_model 列（has=%d err=%v）", has, err)
	}
	rows, err := db.LatestBenchResults()
	if err != nil || len(rows) != 1 {
		db.Close()
		t.Fatalf("读回失败: rows=%d err=%v", len(rows), err)
	}
	if rows[0].EmbedModel != "Qwen3-Embedding-0.6B" || rows[0].Snapshot != "/tmp/snap.db" {
		db.Close()
		t.Fatalf("embed_model 未按配置口径落库/读回: %+v", rows[0])
	}

	// env 覆盖 meta（与 retrieve.ResolveEmbed 同优先级），且行自带的 embed_model（promote）优先
	t.Setenv("MNEMO_EMBED_MODEL", "env-model")
	if err := db.SaveBenchResults("/tmp/set1.jsonl", "pro", "", []store.BenchResult{{Kind: "合计", N: 10, Hit1: 8}}, 5, prov); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/tmp/set2.jsonl", "pro", "", []store.BenchResult{{Kind: "合计", N: 10, Hit1: 7, EmbedModel: "snap-model"}}, 5, prov); err != nil {
		db.Close()
		t.Fatal(err)
	}
	rows, err = db.LatestBenchResults()
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	bySet := map[string]store.BenchResult{}
	for _, r := range rows {
		bySet[r.Set] = r
	}
	if got := bySet["/tmp/set1.jsonl"].EmbedModel; got != "env-model" {
		db.Close()
		t.Fatalf("env 应覆盖 meta 口径: %q", got)
	}
	if got := bySet["/tmp/set2.jsonl"].EmbedModel; got != "snap-model" {
		db.Close()
		t.Fatalf("行自带 embed_model（promote）应优先: %q", got)
	}
	db.Close()

	// 代次键：db_snapshot 或 embed_model 任一不同就不是同一代次
	a := store.BenchResult{Snapshot: "/tmp/a.db", EmbedModel: "m1"}
	if !store.SameGeneration(a, store.BenchResult{Snapshot: "/tmp/a.db", EmbedModel: "m1"}) {
		t.Fatal("同快照同模型应是同一代次")
	}
	if store.SameGeneration(a, store.BenchResult{Snapshot: "/tmp/a.db", EmbedModel: "m2"}) ||
		store.SameGeneration(a, store.BenchResult{Snapshot: "/tmp/b.db", EmbedModel: "m1"}) {
		t.Fatal("换快照或换 embedding 模型应是不同代次（不跨代比）")
	}
}

// TestTopSessionsSkipsMismatchedBody 行向量体长度与 K 不符时（换维度过渡态/手工构造）：
// 跳过该行而不是让 vecmath.Int8Dot 下标越界 panic（查询向量长度已由入口校验）。
func TestTopSessionsSkipsMismatchedBody(t *testing.T) {
	set := &store.VectorSet{
		K:     2,
		IDs:   []string{"short", "long", "ok"},
		Data:  [][]byte{{1}, make([]byte, 8), {127, 0}},
		Norms: []float32{1, 2, 1},
	}
	got := set.TopSessions([]float32{1, 0}, 0, 0)
	if len(got) != 1 || got[0].ID != "ok" {
		t.Fatalf("只应返回长度匹配的行（ok），实际: %+v", got)
	}
}

// TestDoctorVectorLayerMixedModels 表内混两个模型（maintain 增量重建的过渡态）：
// 向量路整条关闭，doctor 必须非零退出并给出重建命令；混模型同时混维度时
// 只报「混着 N 个模型」，不叠报「同模型下混着 N 种维度」（2026-12-29 审查）。
func TestDoctorVectorLayerMixedModels(t *testing.T) {
	dbPath, db, sid := vectorDoctorFixture(t)
	addVectorSession(t, db, "s2", 200)
	setProVectorTier(t, db, "model-a")
	mustSaveVectors(t, db, "model-a", []store.VectorRow{{SessionID: sid, Seg: "title", Vec: []float32{1, 0}}})
	// 第二行换成不同维度（8 维），同时触发「混模型 + 混维度」
	mustSaveVectorsPartial(t, db, "model-b", []store.VectorRow{{SessionID: "s2", Seg: "title", Vec: []float32{1, 0, 0, 0, 0, 0, 0, 0}}})
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("混模型应让 doctor 非零退出:\n%s", out)
	}
	for _, want := range []string{"session_vectors 混着 2 个模型", "vector build --rebuild"} {
		if !strings.Contains(out, want) {
			t.Fatalf("混模型告警缺 %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "同模型下混着") {
		t.Fatalf("混模型时不该叠报「同模型下混着 N 种维度」：\n%s", out)
	}
	if strings.Contains(out, "预算内全量覆盖") {
		t.Fatalf("发过 ⚠ 告警后不该再打「✓ … 预算内全量覆盖」：\n%s", out)
	}
}

// TestDoctorVectorLayerMixedDims 同模型名下混两种维度：sessionVecHeader 直接报错
// （向量路整条关闭），旧实现只查模型数会让 doctor 误报全绿。
func TestDoctorVectorLayerMixedDims(t *testing.T) {
	dbPath, db, sid := vectorDoctorFixture(t)
	addVectorSession(t, db, "s2", 200)
	setProVectorTier(t, db, "model-a")
	mustSaveVectors(t, db, "model-a", []store.VectorRow{{SessionID: sid, Seg: "title", Vec: []float32{1, 0}}})
	mustSaveVectorsPartial(t, db, "model-a", []store.VectorRow{{SessionID: "s2", Seg: "title", Vec: []float32{1, 0, 0, 0, 0, 0, 0, 0}}})
	// 前置确认：这种态确实会让向量路整条关闭
	if _, _, err := db.LoadVectors(0); err == nil || !strings.Contains(err.Error(), "维度") {
		db.Close()
		t.Fatalf("混维度时 LoadVectors 应报维度错误，实际: %v", err)
	}
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("混维度应让 doctor 非零退出:\n%s", out)
	}
	for _, want := range []string{"同模型下混着 2 种维度", "vector build --rebuild"} {
		if !strings.Contains(out, want) {
			t.Fatalf("混维度告警缺 %q:\n%s", want, out)
		}
	}
}

// TestDoctorVectorLayerModelMismatchTierAware pro 档：embed_model 配置 ≠ 库内模型要告警
// （服务连不通时也要报）；base 档：不走向量路，不能报这条与「base 档不调模型」自相矛盾的告警。
func TestDoctorVectorLayerModelMismatchTierAware(t *testing.T) {
	dbPath, db, sid := vectorDoctorFixture(t)
	mustSaveVectors(t, db, "db-model", []store.VectorRow{{SessionID: sid, Seg: "title", Vec: []float32{1, 0}}})
	setProVectorTier(t, db, "cfg-model")
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("pro 档模型不符应让 doctor 非零退出:\n%s", out)
	}
	for _, want := range []string{"embed_model 配置是 cfg-model", "静默闸掉", "db-model"} {
		if !strings.Contains(out, want) {
			t.Fatalf("pro 档模型不符告警缺 %q:\n%s", want, out)
		}
	}

	// 切回 base 档：库/配置原样（模型仍不符），但向量路不开 → 不该再报闸掉/重建
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetTier("base"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("base 档不该因向量路告警非零退出: %v\n%s", err, out)
	}
	for _, bad := range []string{"embed_model 配置是", "静默闸掉", "vector build --rebuild"} {
		if strings.Contains(out, bad) {
			t.Fatalf("base 档不该出现 %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "base 档不调模型") {
		t.Fatalf("base 档应只留「库里有向量但这条路没开」提示:\n%s", out)
	}
}

// TestDoctorVectorLayerLegacyF32 旧 f32 段仍在：读能读但占 4 倍字节，doctor 必须报并给重建命令。
func TestDoctorVectorLayerLegacyF32(t *testing.T) {
	dbPath, db, sid := vectorDoctorFixture(t)
	setProVectorTier(t, db, "legacy-model")
	// 2 维旧 f32 行 = 8 字节（(0, 1)）
	f32 := make([]byte, 8)
	f32[6], f32[7] = 0x80, 0x3f // 1.0 little-endian
	if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES (?1, 'title', 'legacy-model', 2, ?, 1)`, sid, f32); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("旧 f32 段应让 doctor 非零退出:\n%s", out)
	}
	// 必须校验「1 段旧 f32」而不是只查「段旧 f32」：误分类成「0 段旧 f32 + 1 段异常」也会包含后者
	for _, want := range []string{"1 段旧 f32", "vector build --rebuild"} {
		if !strings.Contains(out, want) {
			t.Fatalf("旧 f32 告警缺 %q:\n%s", want, out)
		}
	}
	// 报了 ⚠ 就不能再打「✓ … 全量覆盖」（2026-12-29 审查）
	if strings.Contains(out, "预算内全量覆盖") {
		t.Fatalf("旧 f32 告警后不该再打全量覆盖 ✓：\n%s", out)
	}
}

// TestDoctorVectorLayerOverBudget 超过 64 MB 预算时只覆盖部分会话（丢最旧整会话）：
// doctor 必须报预算截断而不是打「全量覆盖」。
func TestDoctorVectorLayerOverBudget(t *testing.T) {
	dbPath, db, sid := vectorDoctorFixture(t)
	addVectorSession(t, db, "s2", 200)
	setProVectorTier(t, db, "big-model")
	// 每行 32 MB（dim+4 字节，int8 口径）；两行合计 > 64 MB 预算 → 保最新会话、丢最旧会话
	const dim = 32 << 20
	var oldStarted int64
	if err := db.R().QueryRow(`SELECT COALESCE(started_at,0) FROM sessions WHERE id = ?1`, sid).Scan(&oldStarted); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`UPDATE sessions SET started_at = ?1 WHERE id = ?2`, oldStarted, sid); err != nil {
		db.Close()
		t.Fatal(err)
	}
	for _, id := range []string{sid, "s2"} {
		if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
			VALUES (?1, 'title', 'big-model', ?2, zeroblob(?3), 1)`, id, dim, dim+4); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	plan, err := db.VectorBudgetPlan(64 << 20)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if plan.DroppedSessions != 1 {
		db.Close()
		t.Fatalf("预算判定应是丢 1 个最旧会话: %+v", plan)
	}
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("超预算应让 doctor 非零退出:\n%s", out)
	}
	for _, want := range []string{"超出 64 MB 预算", "整会话截断"} {
		if !strings.Contains(out, want) {
			t.Fatalf("预算截断告警缺 %q:\n%s", want, out)
		}
	}
}
