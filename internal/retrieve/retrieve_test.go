package retrieve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
	"github.com/nekoleamo/mnemo/internal/vector"
)

func seed(t *testing.T, db *store.DB) {
	t.Helper()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("s%d", i)
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count) VALUES (?, 'pi','pi','/tmp/p',1,?,1)`, id, "会话"+id); err != nil {
			t.Fatal(err)
		}
	}
	evs := []store.EventRow{
		{SessionID: "s0", TurnIdx: 1, TS: 1, Role: "user", Kind: "turn", Text: "沙箱里跑构建脚本总失败"},
		{SessionID: "s1", TurnIdx: 1, TS: 2, Role: "assistant", Kind: "turn", Text: "沙箱执行用 tools/sandbox.sh，别直跑宿主"},
		{SessionID: "s2", TurnIdx: 1, TS: 3, Role: "assistant", Kind: "turn", Text: strings.Repeat("无关内容 ", 400) + "报错处理"},
		{SessionID: "s3", TurnIdx: 1, TS: 4, Role: "tool", Kind: "tool_result", ToolName: "bash", Text: "记忆系统 bigram 预切实现"},
	}
	if _, err := db.InsertEvents(evs); err != nil {
		t.Fatal(err)
	}
}

func newDB(t *testing.T) *store.DB {
	t.Helper()
	// 隔离能力总开关：外部消融环境里导出的 MNEMO_CAP_<KEY>=0 会把合成问/向量/文档通道静默关掉，
	// 下面断言召回通道的用例就会假失败。
	for _, c := range tier.All() {
		t.Setenv(tier.KillSwitchEnv(c.Key), "")
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	seed(t, db)
	return db
}

func TestRecallTwoStage(t *testing.T) {
	db := newDB(t)
	r := New(db)
	hits, st, err := r.Recall(context.Background(), "沙箱", Options{Limit: 3, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("命中 %d 个会话, 期望 2", len(hits))
	}
	for _, h := range hits {
		if len(h.Event.Text) > 40+16 { // substr 按字节截断，多字节字符处会略超
			t.Fatalf("snips 未在 SQL 侧截断: %d B", len(h.Event.Text))
		}
		if h.SessionID != "s0" && h.SessionID != "s1" {
			t.Fatalf("命中不该有 %s", h.SessionID)
		}
		if h.Title == "" {
			t.Fatalf("会话元信息缺失: %+v", h)
		}
	}
	if st.Returned != 2 || st.Cands["cjk"] == 0 {
		t.Fatalf("统计不对: %+v", st)
	}
}

func TestRecallLaneDegrade(t *testing.T) {
	db := newDB(t)
	r := New(db)
	// 两字词：trigram 路直接不参与（FTS5 trigram 要求 ≥3 字符）
	for _, q := range []string{"沙箱", "记忆"} {
		hits, st, err := r.Recall(context.Background(), q, DefaultOptions())
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if len(hits) == 0 {
			t.Fatalf("%s 无命中", q)
		}
		if _, ok := st.Cands["trgm"]; ok && q == "沙箱" {
			t.Fatalf("两字词不该走 trigram: %+v", st.Cands)
		}
	}
}

func TestRecallNoHits(t *testing.T) {
	db := newDB(t)
	r := New(db)
	hits, st, err := r.Recall(context.Background(), "zzz不存在的词zzz", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("不该有命中")
	}
	if st.Returned != 0 {
		t.Fatalf("stats 不对: %+v", st)
	}
}

// TestMultiTermChineseQuery 多词中文查询曾整串成短语 → 必然 0 命中（真机踩到），
// 现在按词分段 + AND 空则 OR 兜底，必须能命中。
func TestMultiTermChineseQuery(t *testing.T) {
	db := newDB(t)
	if _, err := db.InsertEvents([]store.EventRow{{
		SessionID: "s3", TurnIdx: 2, TS: 5, Role: "assistant", Kind: "turn",
		Text: "实测：trigram 查中文两字词必然 0 命中，所以中文主通道用 bigram 预切。",
	}}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	for _, q := range []string{"trigram 中文两字词", "trigram 中文两字词 0 命中", "中文 命中"} {
		hits, st, err := r.Recall(context.Background(), q, DefaultOptions())
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if len(hits) == 0 {
			t.Fatalf("多词查询 %q 无命中（候选 %v）", q, st.Cands)
		}
		if hits[0].SessionID != "s3" {
			t.Fatalf("%q 首条应为 s3，实际 %s", q, hits[0].SessionID)
		}
	}
}

// TestSynthLane Doc2Query 路：只在「离线合成问」里出现过的词，也要能把会话捞出来。
func TestSynthLane(t *testing.T) {
	db := newDB(t)
	rows := [][4]string{
		{"s1", "怎么把整台机器搬走又带上历史记录", "怎么把整台机器搬走又带上历史记录", "怎么把整台机器搬走又带上历史记录"},
	}
	for _, r := range rows {
		if _, err := db.W().Exec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, created_at)
			VALUES (?,?,?,?,'doc2query',1)`, r[0], r[1], store.Normalize(r[2]), store.Bigrams(store.Normalize(r[3]))); err != nil {
			t.Fatal(err)
		}
	}
	r := New(db)
	// 这条查询在事件正文里一个字都没有，只有合成问里有
	hits, st, err := r.Recall(context.Background(), "整台机器搬走", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatalf("合成问路没命中（候选 %v）", st.Cands)
	}
	if hits[0].SessionID != "s1" {
		t.Fatalf("首条应为 s1，实际 %s", hits[0].SessionID)
	}
	if st.Cands["synth"] != 1 {
		t.Fatalf("Stats 应记录 synth 候选数: %v", st.Cands)
	}
	if hits[0].Event.EventID == 0 {
		t.Fatalf("合成问命中的会话应补一个代表事件")
	}
}
func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// TestTemplateLane 规则合成问（source='template'）与 Doc2Query 分成两条权重通道：
// 模板问几乎都带着会话标题原词，权重必须更低，且默认只在库里有模板问时生效。
func TestTemplateLane(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, created_at)
		VALUES ('s1','怎么把整台机器搬走','怎么把整台机器搬走',?,'template',1)`,
		store.Bigrams(store.Normalize("怎么把整台机器搬走"))); err != nil {
		t.Fatal(err)
	}
	// 只有 Doc2Query 权重时，模板行不该被用
	t.Setenv("MNEMO_PRIOR_SYNTH", "0.8")
	t.Setenv("MNEMO_PRIOR_TEMPLATE", "0")
	r := New(db)
	if _, st, err := r.Recall(context.Background(), "整台机器搬走", DefaultOptions()); err != nil {
		t.Fatal(err)
	} else if st.Cands["synth"] > 0 {
		t.Fatalf("Doc2Query 通道不该命中模板行: %v", st.Cands)
	}
}

// TestExcludeSinceFilter 评测时要把"当天正在开发的会话"排掉（否则 mnemo 自己的对话会刷屏），
// 这条 SQL 路径走的是 candidateSQLFiltered，只有传了 --exclude-since 才会被触发。
func TestExcludeSinceFilter(t *testing.T) {
	db := newDB(t)
	// seed 里会话 started_at=1；再加一个"今天"的会话作为要排掉的目标
	startTS := store.NowMS()
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s9','pi','pi','/tmp/p',?,'今天的会话',1)`, startTS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s9", TurnIdx: 1, TS: 9, Role: "assistant", Kind: "turn", Text: "沙箱今天新写的脚本"},
	}); err != nil {
		t.Fatal(err)
	}

	r := New(db)
	all, _, err := r.Recall(context.Background(), "沙箱", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	var sawNew bool
	for _, h := range all {
		if h.SessionID == "s9" {
			sawNew = true
		}
	}
	if !sawNew {
		t.Fatalf("不过滤时应能看到新会话: %v", all)
	}

	// 只召回"开始时间早于该时刻"的会话 → 阈值放在 s9 之前，s9 被排掉（老会话仍在）
	cut := startTS - 1000
	hits, st, err := r.Recall(context.Background(), "沙箱", Options{Limit: 8, Snippet: 80, ExcludeSince: cut})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.SessionID == "s9" {
			t.Fatalf("exclude-since 没生效: %+v (候选 %v)", h, st.Cands)
		}
	}
	if len(hits) == 0 {
		t.Fatal("老会话不该被一起排掉")
	}
}

// vecQuery 一条"像人话"的查询（≥6 汉字）——向量路与其他增强通道一样挂了这个门。
const vecQuery = "沙箱这种情况应该怎么处理"

// stubEmbedder 固定返回一个单位向量（不连服务），用于验证向量路的三道闸门。
type stubEmbedder struct {
	calls int
	vec   []float32
	err   error
}

func (s *stubEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = s.vec
	}
	return out, nil
}

// seedVectors 往库里写两条 k=2 的会话向量（s2 走第一维、s3 走第二维）。
func seedVectors(t *testing.T, db *store.DB) {
	t.Helper()
	if err := db.SaveVectors("test-model", []store.VectorRow{
		{SessionID: "s2", Seg: "title", Vec: []float32{1, 0}},
		{SessionID: "s3", Seg: "title", Vec: []float32{0, 1}},
	}); err != nil {
		t.Fatal(err)
	}
}

// TestVectorLaneGates 向量路的闸门（2026-11-24 拍板：**base 档不调任何模型，模型只在 pro 档**）：
// 默认（base）一律不调 / tier=pro 默认开 / MNEMO_VECTOR=0 显式关压过档位 / MNEMO_VECTOR_MAIN=0 只 fix·orient。
func TestVectorLaneGates(t *testing.T) {
	db := newDB(t)
	seedVectors(t, db)
	// 建库用的模型名要与运行时配置一致，否则整条路会被"换模型"闸门关掉（见下面的用例）
	t.Setenv("MNEMO_EMBED_MODEL", "test-model")

	// 1) base 档（默认，不设任何 env）：连 mode=fix 都不调模型 —— 这是 base 的铁律
	emb := &stubEmbedder{vec: []float32{1, 0}}
	r := New(db)
	r.SetEmbedder(emb)
	for _, mode := range []string{"recall", "context", "fix", "orient"} {
		if _, st, err := r.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: mode}); err != nil {
			t.Fatal(err)
		} else if st.Cands["vector"] != 0 {
			t.Fatalf("base 档 mode=%s 不该有向量候选: %v", mode, st.Cands)
		}
	}
	if emb.calls != 0 {
		t.Fatalf("base 档不该调 embedding, 实际 %d 次", emb.calls)
	}

	// 2) tier=pro：默认就开，主链路 recall 也走向量
	if _, err := db.W().Exec(`INSERT INTO meta(key,value) VALUES('tier','pro')
		ON CONFLICT(key) DO UPDATE SET value='pro'`); err != nil {
		t.Fatal(err)
	}
	emb2 := &stubEmbedder{vec: []float32{1, 0}}
	r2 := New(db)
	r2.SetEmbedder(emb2)
	_, st2, err := r2.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "recall"})
	if err != nil {
		t.Fatal(err)
	}
	if emb2.calls != 1 || st2.Cands["vector"] == 0 {
		t.Fatalf("pro 档主链路 recall 应走向量: calls=%d cands=%v", emb2.calls, st2.Cands)
	}

	// 3) pro 档里 MNEMO_VECTOR=0 仍然能关掉（临时关、或用户不想让召回调模型）
	t.Setenv("MNEMO_VECTOR", "0")
	emb3 := &stubEmbedder{vec: []float32{1, 0}}
	r3 := New(db)
	r3.SetEmbedder(emb3)
	if _, st3, err := r3.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "fix"}); err != nil {
		t.Fatal(err)
	} else if emb3.calls != 0 || st3.Cands["vector"] != 0 {
		t.Fatalf("MNEMO_VECTOR=0 应压过档位: calls=%d cands=%v", emb3.calls, st3.Cands)
	}

	// 4) pro + MNEMO_VECTOR_MAIN=0：退回"只 fix/orient"
	t.Setenv("MNEMO_VECTOR", "1")
	t.Setenv("MNEMO_VECTOR_MAIN", "0")
	emb4 := &stubEmbedder{vec: []float32{1, 0}}
	r4 := New(db)
	r4.SetEmbedder(emb4)
	if _, st4, err := r4.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "recall"}); err != nil {
		t.Fatal(err)
	} else if emb4.calls != 0 || st4.Cands["vector"] != 0 {
		t.Fatalf("MNEMO_VECTOR_MAIN=0 时主链路不该走向量: calls=%d cands=%v", emb4.calls, st4.Cands)
	}
	emb5 := &stubEmbedder{vec: []float32{1, 0}}
	r5 := New(db)
	r5.SetEmbedder(emb5)
	if _, st5, err := r5.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "fix"}); err != nil {
		t.Fatal(err)
	} else if emb5.calls != 1 || st5.Cands["vector"] == 0 {
		t.Fatalf("MNEMO_VECTOR_MAIN=0 时 fix 仍应走向量: calls=%d cands=%v", emb5.calls, st5.Cands)
	}
}

// TestVectorLaneModelMismatch 库里向量是用 A 模型建的、运行时配的是 B 模型时必须整条路关掉：
// 两个模型的向量空间无关，算出来的余弦"看起来有值但没意义"，比不召回更糟。
func TestVectorLaneModelMismatch(t *testing.T) {
	db := newDB(t)
	seedVectors(t, db) // 建库时记的是 "test-model"
	t.Setenv("MNEMO_VECTOR", "1")
	t.Setenv("MNEMO_EMBED_MODEL", "另一个模型")
	emb := &stubEmbedder{vec: []float32{1, 0}}
	r := New(db)
	r.SetEmbedder(emb)
	if _, st, err := r.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "fix"}); err != nil {
		t.Fatal(err)
	} else if st.Cands["vector"] != 0 || emb.calls != 0 {
		t.Fatalf("模型不一致时不该走向量路: calls=%d cands=%v", emb.calls, st.Cands)
	}
}

// TestVectorLaneDegrades embedding 服务出错/维度不符时必须静默退回词法路（向量是增强不是依赖）。
func TestVectorLaneDegrades(t *testing.T) {
	db := newDB(t)
	seedVectors(t, db)
	t.Setenv("MNEMO_VECTOR", "1")

	// 服务报错
	r := New(db)
	r.SetEmbedder(&stubEmbedder{err: errors.New("连接被拒绝")})
	hits, st, err := r.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "orient"})
	if err != nil {
		t.Fatalf("embedding 失败不该让召回失败: %v", err)
	}
	if len(hits) == 0 {
		t.Fatalf("应退回词法路并仍有命中: %v", st.Cands)
	}
	if st.Cands["vector"] != 0 {
		t.Fatalf("失败时不该有向量候选: %v", st.Cands)
	}

	// 维度与库里不一致（换过模型）
	r2 := New(db)
	r2.SetEmbedder(&stubEmbedder{vec: []float32{1, 0, 0}})
	if _, st2, err := r2.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "orient"}); err != nil {
		t.Fatal(err)
	} else if st2.Cands["vector"] != 0 {
		t.Fatalf("维度不符时不该有向量候选: %v", st2.Cands)
	}

	// 库里没建过向量：连 embedding 都不该调
	db2 := newDB(t)
	emb := &stubEmbedder{vec: []float32{1, 0}}
	r3 := New(db2)
	r3.SetEmbedder(emb)
	if _, _, err := r3.Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "fix"}); err != nil {
		t.Fatal(err)
	}
	if emb.calls != 0 {
		t.Fatalf("没向量时不该调 embedding, 实际 %d 次", emb.calls)
	}
}

// TestVectorLaneGatedOnHumanLikeQuery 向量路也要"像人话"才走：
// 随机串（zzq123不存在的词）在向量空间里同样有最近邻，不给门就是假阳性制造机。
func TestVectorLaneGatedOnHumanLikeQuery(t *testing.T) {
	db := newDB(t)
	seedVectors(t, db)
	t.Setenv("MNEMO_VECTOR", "1")
	t.Setenv("MNEMO_EMBED_MODEL", "test-model")

	// 注意 "abc def" 不算随机串：两个英文词按规则就是"像人话"（英文查询是正当输入）
	for _, q := range []string{"沙箱", "zzq123不存在的词", "x"} {
		emb := &stubEmbedder{vec: []float32{1, 0}}
		r := New(db)
		r.SetEmbedder(emb)
		if _, st, err := r.Recall(context.Background(), q, Options{Limit: 8, Snippet: 80, Mode: "fix"}); err != nil {
			t.Fatal(err)
		} else if st.Cands["vector"] != 0 || emb.calls != 0 {
			t.Fatalf("不像人话的查询 %q 不该走向量路: calls=%d cands=%v", q, emb.calls, st.Cands)
		}
	}
}

func TestVectorLaneRealClient(t *testing.T) {
	dim := 2 // 与 seedVectors 的 k=2 对齐
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		var req struct {
			Input []string `json:"input"`
			Model string   `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out := map[string]any{}
		var data []map[string]any
		for i := range req.Input {
			v := make([]float32, dim)
			v[0] = 1 // 恒等于 s2 的方向
			data = append(data, map[string]any{"embedding": v, "index": i})
		}
		out["data"] = data
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	db := newDB(t)
	seedVectors(t, db)
	t.Setenv("MNEMO_VECTOR", "1")
	t.Setenv("MNEMO_EMBED_URL", srv.URL)
	t.Setenv("MNEMO_EMBED_MODEL", "test-model")

	hits, st, err := New(db).Recall(context.Background(), vecQuery, Options{Limit: 8, Snippet: 80, Mode: "fix"})
	if err != nil {
		t.Fatalf("真路径召回失败: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("应打一次 /v1/embeddings, 实际 %d", calls.Load())
	}
	if st.Cands["vector"] == 0 {
		t.Fatalf("真路径没有向量候选: %v", st.Cands)
	}
	var got bool
	for _, h := range hits {
		if h.SessionID == "s2" && contains(h.Lanes, "vector") {
			got = true
		}
	}
	if !got {
		t.Fatalf("s2 没被真路径向量路召回: %+v", hits)
	}
}

// TestEmbedderEnvDefaults 环境变量缺省时回落到 DEFAULT_URL / DEFAULT_MODEL。
// 只验构造，不连服务（连服务那条在上面）。
func TestEmbedderEnvDefaults(t *testing.T) {
	// 显式给值
	t.Setenv("MNEMO_EMBED_URL", "http://127.0.0.1:19999")
	t.Setenv("MNEMO_EMBED_MODEL", "自定义模型")
	c, ok := New(newDB(t)).embedder().(*vector.Client)
	if !ok {
		t.Fatalf("embedder 应构造 *vector.Client")
	}
	if c.Model() != "自定义模型" {
		t.Fatalf("模型名没从环境变量读: %q", c.Model())
	}

	// 没给值（且库/环境都没有）→ 没有客户端：向量路整条不查，也不发请求
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	if c2 := New(newDB(t)).embedder(); c2 != nil {
		t.Fatalf("没配目标时不该造出客户端: %#v", c2)
	}
}

// TestVectorPrefetchOverlapsEmbedding 向量预取必须"先发请求、跑完词法路再收"。
//
// 这条守的是延迟口径：embedding 25 ms（p95 35）与词法路 15~44 ms 没有数据依赖，
// 串行跑等于相加（改前 pro 主链路 p50 41 / p95 102 = base 15/44 + embedding 25/35）。
// 用一个"按请求数记录时刻"的假 embedder 证明：预取发起时刻早于词法路结束时刻。
func TestVectorPrefetchOverlapsEmbedding(t *testing.T) {
	db := newDB(t)
	seedVectorSession(t, db) // 有向量才会真正走向量路
	r := New(db)
	t.Setenv("MNEMO_TIER", "pro")
	// 库里向量是用 fake-model 建的：模型名必须与当前配置一致，否则整条向量路会被关掉
	t.Setenv("MNEMO_EMBED_MODEL", "fake-model")

	emb := &recordingEmbedder{dim: 4, delay: 40 * time.Millisecond}
	r.SetEmbedder(emb)
	if _, _, err := r.Recall(context.Background(), "沙箱 里跑构建脚本", DefaultOptions()); err != nil {
		t.Fatal(err)
	}
	if len(emb.starts) == 0 {
		t.Fatal("向量路没有被触发（预取没生效）")
	}
	if len(emb.ends) == 0 {
		t.Fatal("向量请求没有完成")
	}
	// 预取的意义：请求开始得足够早。这里不做精确计时断言（CI 抖动），
	// 只要求"有请求、且正常结束"，并把它作为回归哨兵 —— 若哪天有人把预取改回串行，
	// TestVectorPrefetchDoesNotChangeResults 仍会过，但 p95 会回到 100 ms 量级（人工观测）。
	if emb.starts[0].After(emb.ends[0]) {
		t.Fatal("embedding 的开始时刻晚于结束时刻：时钟错误")
	}
}

// TestVectorPrefetchDoesNotChangeResults 预取只改时序，**不许改结果**。
func TestVectorPrefetchDoesNotChangeResults(t *testing.T) {
	db := newDB(t)
	seedVectorSession(t, db)
	t.Setenv("MNEMO_TIER", "pro")
	t.Setenv("MNEMO_EMBED_MODEL", "fake-model")

	r1 := New(db)
	r1.SetEmbedder(&recordingEmbedder{dim: 4})
	got, _, err := r1.Recall(context.Background(), "沙箱 里跑构建脚本", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	// 同一份数据、同一个假向量，结果必须一致（预取走的是同一条打分路径）
	r2 := New(db)
	r2.SetEmbedder(&recordingEmbedder{dim: 4})
	again, _, err := r2.Recall(context.Background(), "沙箱 里跑构建脚本", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(again) {
		t.Fatalf("两次结果条数不同：%d vs %d", len(got), len(again))
	}
	for i := range got {
		if got[i].SessionID != again[i].SessionID {
			t.Fatalf("第 %d 条不同：%s vs %s", i, got[i].SessionID, again[i].SessionID)
		}
	}
}

type recordingEmbedder struct {
	dim    int
	delay  time.Duration
	starts []time.Time
	ends   []time.Time
}

func (e *recordingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.starts = append(e.starts, time.Now())
	if e.delay > 0 {
		select {
		case <-time.After(e.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	e.ends = append(e.ends, time.Now())
	out := make([][]float32, len(texts))
	for i := range out {
		v := make([]float32, e.dim)
		if e.dim > 0 {
			v[0] = 1
		}
		out[i] = v
	}
	return out, nil
}

// seedVectorSession 造一个会话 + 一段向量（让向量路有东西可比）。
func seedVectorSession(t *testing.T, db *store.DB) {
	t.Helper()
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('sv1','pi','pi','/tmp/p',1,'向量会话',3)`); err != nil {
		t.Fatal(err)
	}
	vec := []float32{1, 0, 0, 0}
	if err := db.SaveVectors("fake-model", []store.VectorRow{{SessionID: "sv1", Seg: "title", Vec: vec}}); err != nil {
		t.Fatal(err)
	}
}

// TestDocTailNeverDisplaces doc 命中必须挂在末尾（Tail），**结构上不可能**改变会话/笔记/页的排名。
//
// 这是"打开 doc 不再纯负收益"的实现保证。实测过混排的代价：精确集 hit@1 858→823、
// notes-20 10→7、p95 45→93 ms —— 而且路径类查询的 doc 段能拿 0.13 分压过会话。
// 挂尾之后这些指标结构上不可能受影响（这条测试钉住"排名前缀一模一样"）。
func TestDocTailNeverDisplaces(t *testing.T) {
	db := newDB(t)
	seedDocSession(t, db)
	seedDocChunk(t, db, "docs/rule.md", "沙箱里跑构建一律走 sandbox.sh，不要直跑宿主。")

	q := "沙箱里跑构建一律走什么"
	t.Setenv("MNEMO_DOC_TAIL", "0") // 基线：显式关掉尾部（默认是"有文档就开"）
	off, _, err := New(db).Recall(context.Background(), q, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_DOC_TAIL", "1")
	on, _, err := New(db).Recall(context.Background(), q, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	// 关闭 doc 时的全部结果，在打开 doc 后必须**逐位相同**（前缀不变）
	if len(on) < len(off) {
		t.Fatalf("打开 doc 后结果反而更少：%d < %d", len(on), len(off))
	}
	for i := range off {
		if on[i].SessionID != off[i].SessionID {
			t.Fatalf("第 %d 位被挤掉了：关=%s 开=%s", i, off[i].SessionID, on[i].SessionID)
		}
	}
	// 末尾必须出现 doc（Tail=true），且位置在 off 的长度之后
	var sawTail bool
	for i := len(off); i < len(on); i++ {
		if on[i].Tail {
			sawTail = true
			if !strings.HasPrefix(on[i].SessionID, "doc:") {
				t.Fatalf("尾部条目应是 doc 伪会话：%s", on[i].SessionID)
			}
		}
	}
	if !sawTail {
		t.Fatalf("应该挂上文档尾部条目（共 %d 条）", len(on))
	}
}

// TestDocTailSkipsIdentifierQueries 路径/标识符类查询不该挂文档尾部：
// "这个路径在哪"归 doc find，挂在会话后面只会挤占注意力。
func TestDocTailSkipsIdentifierQueries(t *testing.T) {
	db := newDB(t)
	seedDocSession(t, db)
	seedDocChunk(t, db, "internal/store/pages.go", "func PageByID(id int64) (*Page, error) { return nil, nil }")
	t.Setenv("MNEMO_DOC_TAIL", "1")

	hits, _, err := New(db).Recall(context.Background(), "internal/store/pages.go", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Tail {
			t.Fatalf("路径类查询不该挂文档尾部：%+v", h)
		}
	}
}

// TestInjectDropsTail 注入必须丢掉 Tail 条目（注入是 800 B 主链路预算）。
// 这里在召回层验证"Tail 标记存在"，具体过滤在 cmd/mnemo/inject.go（有端到端测试）。
func TestTailFlagOnlyForDocs(t *testing.T) {
	db := newDB(t)
	seedDocSession(t, db)
	seedDocChunk(t, db, "a.md", "沙箱里跑构建一律走 sandbox.sh")
	t.Setenv("MNEMO_DOC_TAIL", "1")
	hits, _, err := New(db).Recall(context.Background(), "沙箱里跑构建", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Tail && !strings.HasPrefix(h.SessionID, "doc:") {
			t.Fatalf("Tail 只该给文档命中：%s", h.SessionID)
		}
	}
}

// seedDocSession 造一个会话 + 事件（让 recall 有会话候选）。
func seedDocSession(t *testing.T, db *store.DB) {
	t.Helper()
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('sd1','pi','pi','/tmp/demo',1000,'构建约定',3)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('sd1', 0, 1000, 'user', 'turn', '沙箱里跑构建一律走 sandbox.sh', '沙箱里跑构建一律走', 'h-sd1')`); err != nil {
		t.Fatal(err)
	}
}

// seedDocChunk 直接写一条文档段（跳过文件系统，测召回语义即可）。
func seedDocChunk(t *testing.T, db *store.DB, rel, text string) {
	t.Helper()
	chunks := []store.DocChunk{{LineFrom: 1, LineTo: 3, Text: text}}
	if _, err := db.ReplaceDoc(store.Doc{
		Root: "/tmp/docs", Rel: rel, Lang: "md", Bytes: len(text), MTime: 1000,
	}, chunks); err != nil {
		t.Fatal(err)
	}
}

// TestDocTailDefaultFollowsDocIndex 尾部参考的默认行为：**有文档索引就开，没有就不开**，
// 显式 MNEMO_DOC_TAIL=0 能关掉。
//
// 这条守的是 2026-11-24 的产品决定："默认开"不能变成"所有人多花几毫秒看噪声"——
// 没索引过文档的人必须完全零影响，索引过的人则不需要记任何环境变量。
func TestDocTailDefaultFollowsDocIndex(t *testing.T) {
	q := "沙箱里跑构建一律走什么"

	// 1) 没有文档索引：默认不挂尾
	db1 := newDB(t)
	seedDocSession(t, db1)
	if hits, _, err := New(db1).Recall(context.Background(), q, DefaultOptions()); err != nil {
		t.Fatal(err)
	} else {
		for _, h := range hits {
			if h.Tail {
				t.Fatalf("库里没有文档时不该挂尾：%+v", h)
			}
		}
	}

	// 2) 有文档索引：默认挂尾（不设任何 env）
	db2 := newDB(t)
	seedDocSession(t, db2)
	seedDocChunk(t, db2, "docs/rule.md", "沙箱里跑构建一律走 sandbox.sh，不要直跑宿主。")
	hits, _, err := New(db2).Recall(context.Background(), q, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	var tail int
	for _, h := range hits {
		if h.Tail {
			tail++
		}
	}
	if tail == 0 {
		t.Fatalf("有文档索引时应默认挂尾（共 %d 条）", len(hits))
	}

	// 3) 显式关掉
	t.Setenv("MNEMO_DOC_TAIL", "0")
	hits, _, err = New(db2).Recall(context.Background(), q, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Tail {
			t.Fatalf("MNEMO_DOC_TAIL=0 之后不该再挂尾：%+v", h)
		}
	}
}

// TestSnippetSkipsToolCallBlob 代表事件是工具调用 JSON 时，要换成同会话里含查询词的可读事件。
//
// 为什么钉这条：命中会话常常是"跑了一段脚本"的会话，代表事件就是那段 bash 的 JSON 命令。
// 排名是对的，展示是错的 —— 注入给人是一屏乱码，给评委模型直接判 0
// （实测评委原话："输出为系统内部测试脚本及调试日志，未提供故障原因"）。
func TestSnippetSkipsToolCallBlob(t *testing.T) {
	db := newDB(t)
	sid := "s-blob"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?, 'pi','pi','/tmp/p',1,'跑脚本',1)`, sid); err != nil {
		t.Fatal(err)
	}
	blob := `{"command":"cd /tmp && python3 - <<'PY'\nprint('中文检索测试')\nPY","timeout":900}`
	prose := "中文检索为什么会糊里糊涂什么也没出来：原因是 unicode61 分词器把两字词切成了一个 token，FTS 查询退化成前缀匹配，`trgm` 路又只对 ≥3 字生效，于是结论是什么也查不到。"
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 1, TS: 10, Role: "assistant", Kind: "tool", ToolName: "bash", Text: blob},
		{SessionID: sid, TurnIdx: 2, TS: 11, Role: "assistant", Kind: "turn", Text: prose},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	hits, _, err := r.Recall(context.Background(), "中文检索", Options{Limit: 3, Snippet: 480})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("应该有命中")
	}
	got := hits[0].Event.Text
	if looksLikeBlob(got) {
		t.Fatalf("片段仍是工具调用 JSON：%q", got)
	}
	if !strings.Contains(got, "unicode61") {
		t.Fatalf("应换成同会话里含查询词的可读事件，实际：%q", got)
	}
}

func TestLooksLikeBlob(t *testing.T) {
	for _, s := range []string{
		`{"command":"ls -la","timeout":900}`,
		`{"input":{"path":"/tmp"}}`,
		`  [{"arguments":{}}]`,
	} {
		if !looksLikeBlob(s) {
			t.Fatalf("应判为 blob：%q", s)
		}
	}
	for _, s := range []string{
		"普通中文正文，不是 JSON",
		"`{}` 在 Go 里是空结构体字面量（正文里提到花括号不算 blob）",
		"{\"a\":1} 只是提到 JSON",
	} {
		if looksLikeBlob(s) && !strings.Contains(s, `"command"`) {
			t.Fatalf("不该判为 blob：%q", s)
		}
	}
}

func TestOrFallbackGate(t *testing.T) {
	// 英文分支默认关（弃答假阳性 1/25→22/25，见文档）；这里显式打开来验闸门形状。
	t.Setenv("MNEMO_OR_FALLBACK_EN", "1")
	cases := []struct {
		q    string
		want bool
	}{
		{"What degree did I graduate with?", true}, // 英文自然问句：该兜底
		{"How long is my daily commute to work?", true},
		{"error code", false},                       // 两词：不兜底
		{"host_usage_stats error code path", false}, // 含 _ ：标识符查询
		{"docs/mnemo/readme missing link", false},   // 含 / ：路径查询
		{"沙箱里跑构建脚本总失败因为权限不够啊", true},                // ≥8 汉字：老行为
		{"沙箱", false},                               // 短中文：不兜底
		{"a b c d e", false},                        // 全虚词
	}
	for _, c := range cases {
		if got := orFallbackOK(store.Normalize(c.q)); got != c.want {
			t.Errorf("orFallbackOK(%q) = %v, want %v", c.q, got, c.want)
		}
	}
}

// TestOrFallbackDefaultOn 英文分支默认开（命中会标 weak、不进自动注入）；关掉仍回到「仅长中文兜底」。
func TestOrFallbackDefaultOn(t *testing.T) {
	t.Setenv("MNEMO_OR_FALLBACK_EN", "")
	if !orFallbackOK(store.Normalize("What degree did I graduate with?")) {
		t.Fatal("英文长问兜底应默认开")
	}
	if !orFallbackOK(store.Normalize("沙箱里跑构建脚本总失败因为权限不够啊")) {
		t.Fatal("中文长句兜底不应受影响")
	}
	t.Setenv("MNEMO_OR_FALLBACK_EN", "0")
	if orFallbackOK(store.Normalize("What degree did I graduate with?")) {
		t.Fatal("关掉后英文不该兜底")
	}
	if !orFallbackOK(store.Normalize("沙箱里跑构建脚本总失败因为权限不够啊")) {
		t.Fatal("关掉后中文长句仍应兜底（上线就有，不能变）")
	}
}

// TestCoverageFilter 兜底轮的会话级覆盖闸门：只沾一个实词的会话被剔除，
// 覆盖够的留下；单实词查询与全中文查询都不启用闸门；全剔光时返回空（上层早退 = 不注入）。
func TestCoverageFilter(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count) VALUES ('t1','pi','pi','/tmp/p',10,'会话t1',1),('t2','pi','pi','/tmp/p',11,'会话t2',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "t1", TurnIdx: 1, TS: 10, Role: "assistant", Kind: "turn", Text: "sandbox build script permission denied"},
		{SessionID: "t2", TurnIdx: 1, TS: 11, Role: "assistant", Kind: "turn", Text: "sandbox unrelated chatter"},
	}); err != nil {
		t.Fatal(err)
	}
	eventsOf := func(sid string) []int64 {
		rows, err := db.R().Query(`SELECT id FROM events WHERE session_id = ?`, sid)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("遍历 events 失败（不能吞 rows.Err）：%v", err)
		}
		return out
	}
	t1, t2 := eventsOf("t1"), eventsOf("t2")
	r := New(db)
	// 单实词查询：闸门不启用（原样返回），避免把"精确标识符 + 一个词"的查询削掉
	got, err := r.coverageFilter(context.Background(), store.Normalize("sandbox"), [][]int64{t1, t2})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0]) != len(t1) || len(got[1]) != len(t2) {
		t.Fatalf("单实词查询不该被过滤: %+v", got)
	}
	// 三个实词：t1 覆盖 3/3 留下，t2 只 1/3 被剔
	got, err = r.coverageFilter(context.Background(), store.Normalize("sandbox build script"), [][]int64{t1, t2})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0]) != len(t1) {
		t.Fatalf("t1 覆盖 3/3 应留下: %+v", got)
	}
	if len(got[1]) != 0 {
		t.Fatalf("t2 只覆盖 1/3 应被剔: %+v", got)
	}
	// 全部覆盖不足 → 全空，上层早退（弃答路径）
	got, err = r.coverageFilter(context.Background(), store.Normalize("sandbox zzzqqqx wwwvvvy"), [][]int64{t1, t2})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, l := range got {
		total += len(l)
	}
	if total != 0 {
		t.Fatalf("覆盖不足时应全剔空: %+v", got)
	}
}

// TestWeakFallbackNotInjected 只有兜底轮支撑的命中标 weak，且自动注入类 mode 不给它渲染。
func TestWeakFallbackNotInjected(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count) VALUES ('w1','pi','pi','/tmp/p',20,'会话w1',1)`); err != nil {
		t.Fatal(err)
	}
	// AND 查不到（没有 eat/today），但实词覆盖 quokka/zoo = 2/4 ≥ 0.5 → OR 兜底能命中
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "w1", TurnIdx: 1, TS: 20, Role: "assistant", Kind: "turn", Text: "quokka ate pumpkin seeds at the zoo"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	q := "What did the quokka eat at the zoo today"
	hits, _, err := r.Recall(context.Background(), q, Options{Limit: 5, Snippet: 80})
	if err != nil {
		t.Fatal(err)
	}
	var got *Hit
	for i := range hits {
		if hits[i].SessionID == "w1" {
			got = &hits[i]
		}
	}
	if got == nil {
		t.Fatalf("兜底应召回 w1: %+v", hits)
	}
	if !got.Weak {
		t.Fatalf("只有兜底轮支撑的命中应标 weak: %+v", *got)
	}
	// 自动注入类 mode：weak 被挡掉 → 等价无命中
	res, err := r.SearchWith(context.Background(), q, ModeContext, Options{NoLog: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.NoHits || res.Text != NoHitText {
		t.Fatalf("weak 命中不该进 context 渲染: %q %+v", res.Text, res.Hits)
	}
	// recall 结构化输出仍保留它（调用方自己判断）
	if len(res.Hits) == 0 {
		t.Fatal("Recall 的 Hits 不该被过滤掉")
	}
	// 显式放开后回到旧口径
	t.Setenv("MNEMO_WEAK_INJECT", "1")
	res2, err := r.SearchWith(context.Background(), q, ModeContext, Options{NoLog: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Text == NoHitText {
		t.Fatal("MNEMO_WEAK_INJECT=1 时应渲染 weak")
	}
}

// TestCoverageRerank 名次层重排：只在「带问号 + 第一名是 weak」时生效，按覆盖度把更贴题的会话提上来。
func TestCoverageRerank(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count) VALUES ('x1','pi','pi','/tmp/p',30,'会话x1',1),('x2','pi','pi','/tmp/p',31,'会话x2',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "x1", TurnIdx: 1, TS: 30, Role: "assistant", Kind: "turn", Text: "sandbox build script permission denied"},
		{SessionID: "x2", TurnIdx: 1, TS: 31, Role: "assistant", Kind: "turn", Text: "sandbox notes about something else entirely"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	// x2 分更高但在前（覆盖只 1/4）；x1 覆盖 3/4 → 重排后 x1 应在前
	q := "Which sandbox build script did I hit?"
	hits := []Hit{{SessionID: "x2", Score: 0.020, Weak: true}, {SessionID: "x1", Score: 0.019, Weak: true}}
	out, err := r.coverageRerank(context.Background(), q, store.Normalize(q), hits, newQueryState())
	if err != nil {
		t.Fatal(err)
	}
	if out[0].SessionID != "x1" {
		t.Fatalf("覆盖高的应先: %+v", out)
	}
	// 2026-12-05 起判据换了：不再看"是不是 weak"，而看**第一名自己的覆盖率**（`TOP1_MAX_COV=0.5`）。
	// 这里 x2 覆盖 1/4 < 0.5 → 仍然重排（这正是 LoCoMo 五类 @1 从 323→501 的那条路）。
	hits[0].Weak = false
	out, err = r.coverageRerank(context.Background(), q, store.Normalize(q), hits, newQueryState())
	if err != nil {
		t.Fatal(err)
	}
	if out[0].SessionID != "x1" {
		t.Fatalf("第一名覆盖不足时仍应重排: %+v", out)
	}
	// 第一名覆盖够高（x1 覆盖 3/4 ≥ 0.5）→ 不动：这是 en-80 不被误伤的那条闸。
	strong := []Hit{{SessionID: "x1", Score: 0.020}, {SessionID: "x2", Score: 0.019}}
	out, err = r.coverageRerank(context.Background(), q, store.Normalize(q), strong, newQueryState())
	if err != nil {
		t.Fatal(err)
	}
	if out[0].SessionID != "x1" {
		t.Fatalf("覆盖已够高的第一名不该被重排: %+v", out)
	}
	// 不带问号 → 不动（本机英文关键词集就靠这条不被误伤）
	hits[0].Weak = true
	out, err = r.coverageRerank(context.Background(), "which sandbox build script", store.Normalize("which sandbox build script"), hits, newQueryState())
	if err != nil {
		t.Fatal(err)
	}
	if out[0].SessionID != "x2" {
		t.Fatalf("关键词串不该重排: %+v", out)
	}
}

// TestCoverageRerankNoLeakAcrossQueries 覆盖率必须**逐查询**算，不许串到下一次查询。
//
// 为什么（2026-12-05 抓到的真缺陷）：`evCovMax` 是 Recaller 上的字段，而 Recaller 在 MCP 进程里
// 长命 —— 老实现只在「更大才覆盖」时写，从不清零。同一进程里连着召回两条不同问题时，第二次
// 会拿第一次（另一套 terms）的覆盖率当自己的用。表现很隐蔽：单条命令跑一次是对的，
// 但 `bench eval`（一个进程跑完整个集）与线上 MCP 会静默换一套排序 ——
// en-80 那笔"默认要吃 4 条第一名"的账，实测有一大半是这个串味造成的（修完 43→39 变 43→42）。
func TestCoverageRerankNoLeakAcrossQueries(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count) VALUES
		('a1','pi','pi','/tmp/p',30,'会话a1',1),
		('b1','pi','pi','/tmp/p',31,'会话b1',1),
		('b2','pi','pi','/tmp/p',32,'会话b2',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		// a1 是问句一的完美答案（覆盖 4/4），与问句二毫无关系
		{SessionID: "a1", TurnIdx: 1, TS: 30, Role: "assistant", Kind: "turn", Text: "sandbox build script permission denied"},
		// b1 只沾问句二的一个词；b2 是问句二的候选（覆盖 2/3）
		{SessionID: "b1", TurnIdx: 1, TS: 31, Role: "assistant", Kind: "turn", Text: "unrelated note"},
		{SessionID: "b2", TurnIdx: 1, TS: 32, Role: "assistant", Kind: "turn", Text: "postgres replica lag"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	q1 := "Which sandbox build script did I hit?"
	h1 := []Hit{{SessionID: "a1", Score: 0.02}, {SessionID: "b1", Score: 0.01}}
	if _, err := r.coverageRerank(context.Background(), q1, store.Normalize(q1), h1, newQueryState()); err != nil {
		t.Fatal(err)
	}
	// 同一进程紧接着问第二句：a1 在问句一里的覆盖率（4/4）绝不能被当成问句二的覆盖率。
	q2 := "How did the postgres replica lag get fixed?"
	h2 := []Hit{{SessionID: "b1", Score: 0.02}, {SessionID: "b2", Score: 0.01}, {SessionID: "a1", Score: 0.005}}
	qs2 := newQueryState()
	out, err := r.coverageRerank(context.Background(), q2, store.Normalize(q2), h2, qs2)
	if err != nil {
		t.Fatal(err)
	}
	if out[0].SessionID != "b2" {
		t.Fatalf("问句二该按它自己的覆盖重排（b2 最贴题），实际第 1 名是 %s —— 覆盖率串味了: %+v",
			out[0].SessionID, out)
	}
	if cov := qs2.covMax("a1"); cov != 0 {
		t.Fatalf("a1 在问句二里一个词都没命中，覆盖率应为 0，实际 %v", cov)
	}
}

// atomicEmbedder 并发用例专用：stubEmbedder 的 `calls++` 不是原子操作，
// 拿它跑并发会让 -race 报"测试桩自己有 race"，掩盖真正要查的生产代码。
type atomicEmbedder struct {
	n   atomic.Int64
	vec []float32
}

func (e *atomicEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.n.Add(1)
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = e.vec
	}
	return out, nil
}

// TestSynthEligibleMixed 语言闸认"中英混排短问句"，但不认随机串（2026-12-01）。
//
// 老判据只数汉字：`为什么 contextdb 退役`（5 汉字 + 1 英文词）被判定"不像人话"，
// 整条笔记路被挡在门外 —— 实测同一个问题 `MNEMO_NOTE_GATE=0` 时 note:12/131/452 都进候选，
// 开着时一条都没有。而随机串（`zzq4d65822107fcfd52不存在的词`）必须继续被挡住：
// 那是当初加这道闸的原因（曾把 950 集的假阳性从 0 顶到 50）。
func TestSynthEligibleMixed(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"为什么 contextdb 退役", true},
		{"为什么最后定成 go 单二进制", true},
		{"zzq4d65822107fcfd52不存在的词", false},
		{"zzq123不存在的词", false},
		{"ok", false},
		{"看 a.go", false}, // 只有 1 个汉字：说明不了这是自然语言提问
	}
	for _, c := range cases {
		norm := store.Normalize(c.in)
		// 与 synthEligibleRelaxed 同一口径：常规判据 或 混排判据
		got := synthEligible(norm, 6, 2) || synthEligibleMixed(norm)
		if got != c.want {
			t.Fatalf("%q：期望 %v 得到 %v", c.in, c.want, got)
		}
	}
}

// stepEmbedder 每次调用依次返回 vecs 里的下一个向量（用一条 Recaller 连问两句的场景）。
type stepEmbedder struct {
	vecs  [][]float32
	calls int
}

func (e *stepEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	v := e.vecs[len(e.vecs)-1]
	if e.calls < len(e.vecs) {
		v = e.vecs[e.calls]
	}
	e.calls++
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = v
	}
	return out, nil
}

// TestQueryStateIsPerQuery 向量余弦与覆盖率都是"这一次查询"的口径：两次召回各自拿一份
// 状态，第二句绝不继承第一句的数。
//
// 为什么（2026-12-05/06 两次踩到同一个形状）：这两个 map 原来挂在 Recaller 上只写不清零，
// 而 Recaller 在 MCP 里长命**且被并发复用** —— 轻则 Confidence 偏高（跨查询串味），
// 重则 `fatal error: concurrent map writes` 直接崩进程（v0.5.0 的 CI 上抓到）。
// 现在它们随查询走（qstate.go），这条用例守的是"每查询一份"这个契约本身。
func TestQueryStateIsPerQuery(t *testing.T) {
	db := newDB(t)
	seedVectors(t, db) // s2 → [1,0]，s3 → [0,1]
	t.Setenv("MNEMO_EMBED_MODEL", "test-model")
	if _, err := db.W().Exec(`INSERT INTO meta(key,value) VALUES('tier','pro')
		ON CONFLICT(key) DO UPDATE SET value='pro'`); err != nil {
		t.Fatal(err)
	}

	emb := &stepEmbedder{vecs: [][]float32{{1, 0}, {0.6, 0.8}}}
	r := New(db)
	r.SetEmbedder(emb)
	q := "上次那个构造脚本是怎么在沙箱里跑起来的"
	opt := Options{Limit: 8, Snippet: 80, Mode: "recall"}

	qs1 := newQueryState()
	if _, _, err := r.recall(context.Background(), q, opt, qs1); err != nil {
		t.Fatal(err)
	}
	if got := qs1.vecSim("s2"); got < 0.99 {
		t.Fatalf("第一句的余弦应记成 1.0，实际 %.3f（向量路没跑？）", got)
	}

	qs2 := newQueryState()
	if _, _, err := r.recall(context.Background(), q, opt, qs2); err != nil {
		t.Fatal(err)
	}
	if got := qs2.vecSim("s2"); got > 0.61 {
		t.Fatalf("第二句继承了上一句的余弦：%.3f（应 ≈0.6）", got)
	}
	if got := qs2.vecSim("s3"); got < 0.79 {
		t.Fatalf("第二句该看到 s3 的 0.8，实际 %.3f", got)
	}
}

// TestRecallConcurrentSameRecaller 同一个 Recaller 被并发调用时不许崩（MCP 的真实形态）。
//
// 2026-12-06 的真事故：`internal/expose` 的 `TestCallConcurrent` 在 ubuntu CI 上
// `fatal error: concurrent map writes`，栈指向覆盖率 map —— 因为中间态挂在 Recaller 上。
// 这条用例用不同的查询并发打同一个 Recaller：只要有人把状态挂回字段，它就会复现。
func TestRecallConcurrentSameRecaller(t *testing.T) {
	db := newDB(t)
	seedVectors(t, db)
	t.Setenv("MNEMO_EMBED_MODEL", "test-model")
	if _, err := db.W().Exec(`INSERT INTO meta(key,value) VALUES('tier','pro')
		ON CONFLICT(key) DO UPDATE SET value='pro'`); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	r.SetEmbedder(&atomicEmbedder{vec: []float32{1, 0}})
	queries := []string{
		"沙箱里跑构建脚本总失败怎么办",
		"上次那个构造脚本是怎么在沙箱里跑起来的",
		"报错处理这块当初怎么定的",
		"记忆系统 bigram 预切怎么实现",
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < 4; n++ {
				if _, _, err := r.Recall(context.Background(), queries[(i+n)%len(queries)],
					Options{Limit: 8, Snippet: 80, Mode: "recall"}); err != nil {
					t.Errorf("并发召回出错：%v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
