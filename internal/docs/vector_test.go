package docs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// fakeEmbed 一个确定性的假 embedding 服务：dim 维，按"字符 bigram 的哈希"填。
//
// 为什么不用真模型：这几条用例考的是**管线**（建向量/增量/融合/降级），不是模型质量。
// 假服务让"哪段该靠前"变成可手算的事实，用例才不会随模型换版本而碎。
func fakeEmbed(t *testing.T, dim int, delay time.Duration) (*httptest.Server, *int64) {
	t.Helper()
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		if delay > 0 {
			time.Sleep(delay)
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		type item struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		resp := struct {
			Data []item `json:"data"`
		}{}
		for i, text := range req.Input {
			v := make([]float32, dim)
			for j, r := range []rune(strings.ToLower(text)) {
				v[(int(r)*7+j)%dim] += 1
			}
			// 归一化（真实服务也返回单位向量方向的东西；这里只是为了好算）
			resp.Data = append(resp.Data, item{Embedding: v, Index: i})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestBuildVectorsNegativeLimitErrors 负 limit 必须报错，不能静默当"全部"
// （2026-12-31 审查 · class=flag-silent-override）。
func TestBuildVectorsNegativeLimitErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("# 沙箱\n\n构建走 tools/sandbox.sh。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	srv, _ := fakeEmbed(t, 8, 0)
	client := vector.New(srv.URL, "fake-8", 5*time.Second)
	if _, err := BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4, Limit: -1}); err == nil ||
		!strings.Contains(err.Error(), "limit") {
		t.Fatalf("负 limit 应报错，得到：%v", err)
	}
}

// TestBuildVectorsIncremental 建向量必须能增量：水位命中就跳过，改了文件就重算。
//
// 这是派生数据的生命线（§106 的教训）：没有水位，每次都是全量 10 分钟；水位不看
// mtime/bytes，改过的文件就永远是旧规则算的向量。
func TestBuildVectorsIncremental(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.md", "# 沙箱\n\n构建一律走 tools/sandbox.sh，不要直跑宿主。\n")
	write("b.md", "# 向量\n\n向量超时用 MNEMO_VECTOR_TIMEOUT_MS 配。\n")

	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	srv, calls := fakeEmbed(t, 8, 0)
	client := vector.New(srv.URL, "fake-8", 5*time.Second)

	res, err := BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.Docs != 2 || res.Chunks == 0 || res.Dim != 8 {
		t.Fatalf("首次建向量结果不对：%+v", res)
	}
	if *calls == 0 {
		t.Fatal("应该至少请求一次 embedding 服务")
	}

	// 再跑一次：水位命中 → 全部跳过、零请求
	before := atomic.LoadInt64(calls)
	res, err = BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.Docs != 0 || res.Skipped != 2 {
		t.Fatalf("增量应当全部跳过，得到 %+v", res)
	}
	if atomic.LoadInt64(calls) != before {
		t.Fatal("水位命中时不该再请求 embedding 服务")
	}

	// 改一个文件 + 重新索引 → 只重算那一个
	write("b.md", "# 向量\n\n向量超时与权重都在 docs/环境变量.md 里。\n")
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	res, err = BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.Docs != 1 || res.Skipped != 1 {
		t.Fatalf("改了 1 个文件应当只重算 1 个，得到 %+v", res)
	}

	// --force 全量：跳过 0
	res, err = BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 0 || res.Docs != 2 {
		t.Fatalf("--force 应当全部重算，得到 %+v", res)
	}

	// 回滚：清空后 coverage 归零、水位也清（否则下次会"跳过所有文件"）
	if _, err := db.ClearDocVectors(); err != nil {
		t.Fatal(err)
	}
	with, total, err := db.DocVectorCoverage("fake-8")
	if err != nil {
		t.Fatal(err)
	}
	if with != 0 || total == 0 {
		t.Fatalf("clear 后覆盖应为 0/%d，得到 %d/%d", total, with, total)
	}
	if len(db.DocVectorState("fake-8").Files) != 0 {
		t.Fatal("clear 必须同时清水位，否则下次增量会把所有文件当成没变而全部跳过")
	}
}

// TestDocFindRRFWeightZeroByteIdentical w=0 必须与改造前的纯 FTS 输出**逐字节一致**。
//
// 为什么这么严：这条是回滚路径的唯一保证 —— 关掉向量就等于回到 A1，不多一个字、
// 不少一条结果。宽松成"hit@k 一样"就漏掉了排序微调与分数变化。
func TestDocFindRRFWeightZeroByteIdentical(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.md"),
		[]byte("# 沙箱\n\n构建一律走 tools/sandbox.sh，不要直跑宿主。\n\n# 向量\n\n超时用 MNEMO_VECTOR_TIMEOUT_MS。\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	srv, _ := fakeEmbed(t, 8, 0)
	client := vector.New(srv.URL, "fake-8", 5*time.Second)
	if _, err := BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4}); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{"沙箱怎么跑构建", "MNEMO_VECTOR_TIMEOUT_MS", "向量超时怎么配"} {
		base, err := Find(db, q, 8)
		if err != nil {
			t.Fatal(err)
		}
		w0, info, err := FindWith(db, q, 8, VecOpt{Weight: 0, Client: client})
		if err != nil {
			t.Fatal(err)
		}
		if info.Why != "off" {
			t.Fatalf("w=0 应当报 off，得到 %q", info.Why)
		}
		a, _ := json.Marshal(base)
		b, _ := json.Marshal(w0)
		if string(a) != string(b) {
			t.Fatalf("w=0 的输出与纯 FTS 不一致：\n  fts: %s\n  w=0: %s", a, b)
		}
	}
}

// TestDocVectorTimeoutFallsBack 服务不响应时必须**静默退回纯 FTS**，且报清楚 why。
//
// 为什么加超时而不是等它：doc find 是交互命令，一次 3 秒的等待会让人以为卡死了；
// 而"慢一拍但结果对"是完全可以接受的降级（方案 §2.3 的降级条款）。
func TestDocVectorTimeoutFallsBack(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.md"),
		[]byte("# 沙箱\n\n构建一律走 tools/sandbox.sh，不要直跑宿主。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	slow, _ := fakeEmbed(t, 8, 200*time.Millisecond)
	client := vector.New(slow.URL, "fake-8", time.Second)

	hits, info, err := FindWith(db, "沙箱怎么跑构建", 8, VecOpt{Weight: 1.0, Timeout: 20 * time.Millisecond, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if info.State != "skipped" || info.Why != "timeout" {
		t.Fatalf("超时应当 skipped/timeout，得到 %+v", info)
	}
	base, err := Find(db, "沙箱怎么跑构建", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != len(base) {
		t.Fatalf("降级后应当与纯 FTS 结果相同：%d ≠ %d", len(hits), len(base))
	}
}

// TestDocVectorShapeGateSkips 精确标识符/代码行这类查询连 embedding 都不该调。
//
// 依据（方案 §2.3 查询侧）：形状门复用 rank.SkipDeep —— 这类答案"在第几行"是
// 词法路的强项，走向量只会把答案换成"语义相近的一段"，还白花 30 ms。
func TestDocVectorShapeGateSkips(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.md"),
		[]byte("# 沙箱\n\n构建一律走 tools/sandbox.sh。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	srv, calls := fakeEmbed(t, 8, 0)
	client := vector.New(srv.URL, "fake-8", time.Second)
	_, info, err := FindWith(db, "internal/store/schema.go:120", 8, VecOpt{Weight: 1.0, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if info.Why != "shape" {
		t.Fatalf("路径型查询应当被形状门挡下，得到 %+v", info)
	}
	if n := atomic.LoadInt64(calls); n != 0 {
		t.Fatalf("形状门挡下的查询不该请求 embedding 服务（实际 %d 次）", n)
	}
}

// TestDocVectorMissingIsReported 没建向量时要报 notbuilt，而不是"服务坏了"。
func TestDocVectorMissingIsReported(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.md"),
		[]byte("# 沙箱\n\n构建一律走 tools/sandbox.sh。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	srv, _ := fakeEmbed(t, 8, 0)
	client := vector.New(srv.URL, "fake-8", time.Second)
	_, info, err := FindWith(db, "沙箱怎么跑构建", 8, VecOpt{Weight: 1.0, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if info.Why != "notbuilt" {
		t.Fatalf("没建向量时应当报 notbuilt，得到 %+v", info)
	}
}

// TestDocVectorFusionOrdersByVector 融合必须真的按两条名次走（不是"向量只当摆设"）。
//
// 手法：不建真向量，直接往库里写两条**方向相反**的段向量（a.md 与查询反向、b.md 同向），
// 假服务只负责把查询变成 [1,0,…]。这样"谁该靠前"是手算出来的，用例不依赖模型质量。
func TestDocVectorFusionOrdersByVector(t *testing.T) {
	db, chunksOf := indexTwoDocs(t)

	// a.md 与查询反向、b.md 同向（都一样长，只有符号不同）
	vec := func(sign float32) ([]int8, float32) {
		v := []float32{sign, 0, 0, 0, 0, 0, 0, 0}
		return quantizeNormalized(v)
	}
	rows := []store.DocVectorRow{}
	for _, id := range chunksOf["a.md"] {
		q, sc := vec(-1)
		rows = append(rows, store.DocVectorRow{ChunkID: id, Vec: q, Scale: sc})
	}
	for _, id := range chunksOf["b.md"] {
		q, sc := vec(1)
		rows = append(rows, store.DocVectorRow{ChunkID: id, Vec: q, Scale: sc})
	}
	if err := db.SaveDocVectors("fake-8", rows, false); err != nil {
		t.Fatal(err)
	}

	srv, _ := fixedEmbed(t, []float32{1, 0, 0, 0, 0, 0, 0, 0})
	client := vector.New(srv.URL, "fake-8", time.Second)

	// 英文问句（中文库里 FTS 一条都不出）→ 只能靠向量路捡回来
	const q = "how to run the sandbox build script"
	fts, err := Find(db, q, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(fts) > 0 {
		t.Fatalf("这条用例的前提是 FTS 无命中，实际 %d 条", len(fts))
	}
	hits, info, err := FindWith(db, q, 8, VecOpt{Weight: 2.0, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if info.State != "used" || info.Hits == 0 {
		t.Fatalf("向量路应当命中，得到 %+v", info)
	}
	if len(hits) == 0 || hits[0].Rel != "b.md" {
		got := ""
		if len(hits) > 0 {
			got = hits[0].Rel
		}
		t.Fatalf("融合后首条应当是 b.md（同向），得到 %q", got)
	}
}

// TestDocVectorFusionKeepsFtsTopWhenWeightSmall FTS 的强命中不能被一条弱向量候选顶掉。
//
// 依据（A1 判据）：向量只补 FTS 答不了的题。若 w 小的时候 FTS 首条就掉位，
// 说明融合把"A1 已经排对的"也动了，那是回退而不是增益。
func TestDocVectorFusionKeepsFtsTopWhenWeightSmall(t *testing.T) {
	db, chunksOf := indexTwoDocs(t)
	// a.md 是 FTS 的首条；给它**反向**向量，b.md 给同向向量
	rows := []store.DocVectorRow{}
	add := func(ids []int64, sign float32) {
		for _, id := range ids {
			q, sc := quantizeNormalized([]float32{sign, 0, 0, 0, 0, 0, 0, 0})
			rows = append(rows, store.DocVectorRow{ChunkID: id, Vec: q, Scale: sc})
		}
	}
	add(chunksOf["a.md"], -1)
	add(chunksOf["b.md"], 1)
	if err := db.SaveDocVectors("fake-8", rows, false); err != nil {
		t.Fatal(err)
	}
	srv, _ := fixedEmbed(t, []float32{1, 0, 0, 0, 0, 0, 0, 0})
	client := vector.New(srv.URL, "fake-8", time.Second)
	const q = "沙箱怎么跑构建" // a.md 的短语命中
	fts, err := Find(db, q, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(fts) == 0 || fts[0].Rel != "a.md" {
		t.Fatalf("前提：FTS 首条应当是 a.md，实际 %v", fts)
	}
	hits, _, err := FindWith(db, q, 8, VecOpt{Weight: 0.2, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Rel != "a.md" {
		t.Fatalf("w=0.2 时 FTS 首条不该掉位，得到首条 %q", hits[0].Rel)
	}
}

// fixedEmbed 无论入参是什么都返回同一个向量（融合用例的查询侧手算桩）。
func fixedEmbed(t *testing.T, v []float32) (*httptest.Server, *int64) {
	t.Helper()
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		resp := struct {
			Data []item `json:"data"`
		}{}
		for i := range req.Input {
			resp.Data = append(resp.Data, item{Embedding: v, Index: i})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// indexTwoDocs 造一个两文档的库，返回 文件 → 段 id 的映射（融合用例要手写段向量）。
func indexTwoDocs(t *testing.T) (*store.DB, map[string][]int64) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.md"),
		[]byte("# 沙箱\n\n沙箱构建一律走 tools/sandbox.sh，不要直跑宿主。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.md"),
		[]byte("# 天气\n\n今天天气不错，适合出门散步。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListDocs("", 10)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]int64{}
	for _, d := range list {
		chunks, err := db.DocChunksOfDoc(d.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range chunks {
			out[d.Rel] = append(out[d.Rel], c.ID)
		}
	}
	return db, out
}

// TestDocVectorChunkIDsSurviveReindex 重建索引后 chunk id 会变，向量必须跟着重建而不是错位。
//
// 这条钉住增量脑子的那个假设：chunk_id 是"这一版切段"的 id，切段一变就全换，
// 所以水位必须按 docs.mtime/bytes 而不是"这个 chunk 有没有向量"。
func TestDocVectorChunkIDsSurviveReindex(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "a.md")
	if err := os.WriteFile(full, []byte("# 一\n\n沙箱构建。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	srv, _ := fakeEmbed(t, 8, 0)
	client := vector.New(srv.URL, "fake-8", time.Second)
	if _, err := BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4}); err != nil {
		t.Fatal(err)
	}
	// 改内容 + 立刻重新索引（mtime 可能同毫秒，靠 size 变化触发）
	if err := os.WriteFile(full, []byte("# 一\n\n沙箱构建一律走 tools/sandbox.sh，不要直跑宿主。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Index(db, Opt{Root: dir}); err != nil {
		t.Fatal(err)
	}
	res, err := BuildVectors(t.Context(), db, client, BuildOpt{Batch: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.Docs != 1 {
		t.Fatalf("改了文件应当重算 1 个文件，得到 %+v", res)
	}
	// 不留孤儿向量（否则 LoadDocVectors 的 JOIN 会悄悄漏段，覆盖率却还是 100%）
	with, total, err := db.DocVectorCoverage("fake-8")
	if err != nil {
		t.Fatal(err)
	}
	if with != total {
		t.Fatalf("重建后覆盖应当 100%%，得到 %d/%d", with, total)
	}
	if got := countOrphanVectors(t, db); got != 0 {
		t.Fatalf("有 %d 条孤儿向量（chunk 已删、向量还在）", got)
	}
}

func countOrphanVectors(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM embeddings e
		LEFT JOIN doc_chunks c ON c.id = e.chunk_id
		WHERE e.chunk_kind='doc' AND c.id IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
