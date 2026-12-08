package retrieve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// stubRerank 一个假的重排服务：按 documents 里的标记给分（"好"=1，"坏"=0）。
func stubRerank(t *testing.T, wantQuery string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Errorf("解请求: %v", err)
			return
		}
		if wantQuery != "" && body.Query != wantQuery {
			t.Errorf("query 没原样转过去: %q", body.Query)
		}
		type row struct {
			Index int     `json:"index"`
			Score float64 `json:"relevance_score"`
		}
		out := make([]row, 0, len(body.Documents))
		for i, d := range body.Documents {
			s := 0.0
			if strings.HasPrefix(d, "好") {
				s = 1
			}
			out = append(out, row{i, s})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": out})
	}))
}

func hit(name string) Hit {
	return Hit{SessionID: name, Title: name, Event: EventHit{Text: name + " 的正文"}}
}

// TestRerankGateSkipsLexicalHead 查询类闸门：首名已经有逐字/词法命中时不重排。
//
// 为什么守：同一个 reranker 对"精确串查询"是负收益（needles-950 @1 635→623、
// xling 39→38），对"复述查询"是 +5~+7（paraphrase-60 14→19/21）。闸门就是这条分界线。
func TestRerankGateSkipsLexicalHead(t *testing.T) {
	t.Setenv("MNEMO_RERANK_GATE", "") // 默认档 = lex
	lex := []Hit{{SessionID: "s1", Event: EventHit{Text: "x"}, Lanes: []string{"cjk", "fts"}}}
	if rerankWorthIt(lex) {
		t.Fatal("首名有词法命中时不该重排（默认 lex 档）")
	}
	pure := []Hit{{SessionID: "s1", Event: EventHit{Text: "x"}, Lanes: []string{"synth", "vector"}}}
	if !rerankWorthIt(pure) {
		t.Fatal("只有合成问/向量命中时该重排")
	}
	// 放宽档：只有子串命中才跳过
	t.Setenv("MNEMO_RERANK_GATE", "trgm")
	if !rerankWorthIt(lex) {
		t.Fatal("trgm 档下 cjk/fts 命中不阻塞重排")
	}
	if rerankWorthIt([]Hit{{Lanes: []string{"trgm"}}}) {
		t.Fatal("trgm 档下子串命中该阻塞重排")
	}
}

// TestRerankHeadReordersHeadOnly 只动头部名次：前 K 按分数重排，K 之后的顺序原样，
// 分值/候选集一个都不动。
func TestRerankHeadReordersHeadOnly(t *testing.T) {
	srv := stubRerank(t, "问句")
	defer srv.Close()
	t.Setenv("MNEMO_RERANK_URL", srv.URL)
	t.Setenv("MNEMO_RERANK_TOPN", "3")

	r := New(newDB(t))
	r.tierCache = "pro"      // 档位闸：通道只在 pro 档
	r.tierOnce.Do(func() {}) // 让懒加载不覆盖上面的手工值
	hits := []Hit{hit("坏1"), hit("好2"), hit("坏3"), hit("好4"), hit("坏5")}
	for i := range hits {
		hits[i].Score = float64(len(hits) - i) // 主链路原分：降序
	}
	out, ok := r.rerankHead(context.Background(), "问句", hits)
	if !ok {
		t.Fatal("该重排成功")
	}
	// 头部 3 段里只有 "好2" 得 1 分 → 它上第一；同分保持原次序（坏1 排在坏3 前）
	got := []string{out[0].SessionID, out[1].SessionID, out[2].SessionID}
	if strings.Join(got, ",") != "好2,坏1,坏3" {
		t.Fatalf("头部重排不对：%v", got)
	}
	// K 之后必须原样（好4、坏5 没送去重排）
	if out[3].SessionID != "好4" || out[4].SessionID != "坏5" {
		t.Fatalf("K 之后的顺序被动过：%s %s", out[3].SessionID, out[4].SessionID)
	}
	// 分值不被动过
	for i, h := range out {
		if h.Score == 0 {
			t.Fatalf("第 %d 条的分值被抹了", i)
		}
	}
}

// TestRerankFailOpen 服务挂了/超时/形状不对 → 原顺序返回，绝不阻塞召回。
func TestRerankFailOpen(t *testing.T) {
	// 1) 服务不在
	t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:1/rerank")
	t.Setenv("MNEMO_RERANK_TIMEOUT_MS", "120")
	r := New(newDB(t))
	r.tierCache = "pro"
	r.tierOnce.Do(func() {})
	hits := []Hit{hit("坏1"), hit("好2")}
	out, ok := r.rerankHead(context.Background(), "问句", hits)
	if ok || out[0].SessionID != "坏1" {
		t.Fatalf("服务不在时该原样放行：ok=%v %s", ok, out[0].SessionID)
	}

	// 2) 超时（服务故意不回）
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer slow.Close()
	t.Setenv("MNEMO_RERANK_URL", slow.URL)
	t.Setenv("MNEMO_RERANK_TIMEOUT_MS", "80")
	out, ok = r.rerankHead(context.Background(), "问句", hits)
	if ok {
		t.Fatal("超时该放行原顺序")
	}
	if out[0].SessionID != "坏1" {
		t.Fatalf("超时后顺序被动过：%s", out[0].SessionID)
	}

	// 3) 形状不对（少返回一段）
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"index":0,"relevance_score":9}]}`))
	}))
	defer bad.Close()
	t.Setenv("MNEMO_RERANK_URL", bad.URL)
	t.Setenv("MNEMO_RERANK_TIMEOUT_MS", "500")
	if _, ok := r.rerankHead(context.Background(), "问句", hits); ok {
		t.Fatal("段数对不上该放行原顺序")
	}
}

// TestRerankOffByDefaultAndBaseTier 默认关；base 档即使配了地址也不调（铁律：base 零模型）。
func TestRerankOffByDefaultAndBaseTier(t *testing.T) {
	hits := []Hit{hit("坏1"), hit("好2")}
	// 1) 没配地址
	r := New(newDB(t))
	r.tierCache = "pro"
	r.tierOnce.Do(func() {})
	t.Setenv("MNEMO_RERANK_URL", "")
	if r.rerankOn() {
		t.Fatal("没配地址时通道必须关")
	}
	if _, ok := r.rerankHead(context.Background(), "问句", hits); ok {
		t.Fatal("关着的时候不该发请求")
	}
	// 2) 配了地址但 base 档
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	t.Setenv("MNEMO_RERANK_URL", srv.URL)
	r2 := New(newDB(t))
	r2.tierCache = "base"
	r2.tierOnce.Do(func() {})
	if r2.rerankOn() {
		t.Fatal("base 档不许开重排（模型通道）")
	}
	if calls != 0 {
		t.Fatalf("base 档不该发请求，实际 %d 次", calls)
	}
}

// TestRerankTextModeDefaultUnchanged 默认（snippet）必须逐字节不变。
//
// 2026-12-01 的实验：把"标题 + 命中片段"换成会话卡 digest（结论骨架）或两者拼接，
// 在 paraphrase-60 上 **强负**（@1 23 → 6/6、@3 25 → 14/14），延迟 +100~250 ms。
// 旋钮留着（下次重试直接开），但默认值必须完全等于历史行为。
func TestRerankTextModeDefaultUnchanged(t *testing.T) {
	t.Setenv("MNEMO_RERANK_TEXT", "")
	h := hit("01aaa")
	want := rerankHitText(h)
	if got := rerankHitTextMode(h, rerankTextMode(), nil); got != want {
		t.Fatalf("默认路径必须等于 rerankHitText：%q vs %q", got, want)
	}
	// 未知值也退回 snippet（拼错不能变成"静默换文本来源"）
	t.Setenv("MNEMO_RERANK_TEXT", "Card")  // 大小写不敏感
	t.Setenv("MNEMO_RERANK_TEXT", "cardX") // 未知
	if got := rerankTextMode(); got != rerankTextSnippet {
		t.Fatalf("未知取值应退回 snippet，得到 %q", got)
	}
}

// TestRerankTextCardUsesSameByteCap 换了文本来源也不能换长度：
// 不截断时延迟从 290 ms 涨到 730 ms（那次实验两个变量一起动了）。
func TestRerankTextCardUsesSameByteCap(t *testing.T) {
	t.Setenv("MNEMO_RERANK_DOC_BYTES", "24")
	h := hit("01aaa")
	long := strings.Repeat("结论", 40)
	got := rerankHitTextMode(h, rerankTextCard, map[string]store.Card{h.SessionID: {Digest: long}})
	if len(got) > 24 {
		t.Fatalf("卡摘要也必须截到 DOC_BYTES：%d 字节", len(got))
	}
	// 没有卡就退回 snippet（不能让"没建卡"变成"送空文本"）
	if got := rerankHitTextMode(h, rerankTextCard, nil); got != rerankHitText(h) {
		t.Fatalf("无卡时应退回 snippet，得到 %q", got)
	}
}

// TestRerankDegradedCounted 静默放行必须**可数**。
//
// 2026-12-01 实测：服务被灌满时 paraphrase 从 23/25/27 掉到 20/24/27、p95 649 ms，
// 看起来像"参数变差"，其实是重排超时整批降级。放行是对的，但看数字的人必须能分辨。
func TestRerankDegradedCounted(t *testing.T) {
	ResetRerankDegraded()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	t.Setenv("MNEMO_RERANK_URL", srv.URL)
	t.Setenv("MNEMO_RERANK_TIMEOUT_MS", "200")

	r := &Recaller{}
	hits := []Hit{hit("a"), hit("b")}
	out, ok := r.rerankHeadN(context.Background(), "q", hits, 2)
	if ok {
		t.Fatal("服务不可用时不该报“重排成功”")
	}
	if out[0].SessionID != "a" || out[1].SessionID != "b" {
		t.Fatalf("失败要原顺序放行，得到 %v", out)
	}
	if n := RerankDegraded(); n != 1 {
		t.Fatalf("降级次数应为 1，得到 %d", n)
	}
	ResetRerankDegraded()
	if n := RerankDegraded(); n != 0 {
		t.Fatalf("重新计数失败：%d", n)
	}
}

// TestRerankIsLocal 只有 localhost 与回环 IP 算"不离机"，其余一律按远端。
//
// 为什么这条要单测：它是"外发闸"的唯一真值。判宽了 = 静默外发（标题里全是个人路径），
// 判死了 = 自托管在局域网 GPU 盒上的人每次都得开开关。所以规则要窄且写死：
// DNS 能把任何名字指到任何地方，所以**主机名一律不算本机**（`localhost` 除外）。
func TestRerankIsLocal(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"http://127.0.0.1:18202/rerank", true},
		{"http://localhost:18202/rerank", true},
		{"http://localhost/rerank", true},
		{"http://[::1]:18202/rerank", true},
		{"http://127.0.0.2:18202/rerank", true}, // 整个 127/8 都是回环
		{"https://api.example.com/rerank", false},
		{"http://192.168.1.9:18202/rerank", false}, // 局域网也是"出机器"
		{"http://gpu-box.local/rerank", false},
		{"http://10.0.0.1/rerank", false},
		{"", false},
		{"::garbage::", false},
	}
	for _, c := range cases {
		if got := RerankIsLocal(c.url); got != c.want {
			t.Errorf("RerankIsLocal(%q) = %v，期望 %v", c.url, got, c.want)
		}
	}
}

// TestRerankRemoteBlockedByDefault 远端地址在没显式开启外发时，**一个包都不发**。
//
// 判据写法：默认（REMOTE 未设）必须返回 errRerankRemoteBlocked 且计数 +1；
// 开了（REMOTE=1）则必须换一种失败（连接错误）—— 这条区分很关键：
// 两者在"召回结果"上完全一样（都放行原顺序），只有计数/doctor 能告诉人"是没发还是发不出去"。
func TestRerankRemoteBlockedByDefault(t *testing.T) {
	db := newDB(t)
	r := New(db)
	ctx := context.Background()
	docs := []string{"a", "b"}
	remote := "http://203.0.113.7:9/rerank" // TEST-NET-3：保证不可路由，且不是回环

	// 自己钉住地址（2026-12-08 审查 C1）：本机 shell 常驻 `MNEMO_RERANK_URL`，
	// 用例继承之后"空地址"这条分支根本测不到，整包在开发机上红着跑。
	// 只在 cmd/mnemo 的 TestMain 里清 MNEMO_* 不够 —— 别的包也有同样的坑。
	t.Setenv("MNEMO_RERANK_URL", "")
	// 同类泄漏只修了一半（2026-12-08 审查）：RerankRemoteAllowed 读的是 MNEMO_RERANK_REMOTE，
	// 外壳 export 了 1 也会让"空地址应被拦"直接失败。必须写 "0" —— envInt 把空串当未设、
	// 会回落到权重文件里的值。
	t.Setenv("MNEMO_RERANK_REMOTE", "0")
	ResetRerankRemoteBlocked()
	// 空地址（没配 MNEMO_RERANK_URL）也算远端：宁严不松
	if _, err := r.postRerank(ctx, "q", docs); err == nil || !strings.Contains(err.Error(), "远端地址被拦") {
		t.Fatalf("空地址应被拦，实际 err=%v", err)
	}
	t.Setenv("MNEMO_RERANK_URL", remote)
	ResetRerankRemoteBlocked()
	start := time.Now()
	_, err := r.postRerank(ctx, "q", docs)
	if err == nil || !strings.Contains(err.Error(), "远端地址被拦") {
		t.Fatalf("远端地址默认应被拦，实际 err=%v", err)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("被拦时不该有任何网络等待（%v）—— 说明真的发出去了", took)
	}
	if got := RerankRemoteBlocked(); got != 1 {
		t.Fatalf("被拦计数应为 1，实际 %d", got)
	}

	t.Setenv("MNEMO_RERANK_REMOTE", "1")
	ResetRerankRemoteBlocked()
	_, err = r.postRerank(ctx, "q", docs)
	if err == nil {
		t.Fatal("不可路由的地址应该出错（这不是放行，只是失败）")
	}
	if strings.Contains(err.Error(), "远端地址被拦") {
		t.Fatalf("REMOTE=1 时不该再被拦，实际 %v", err)
	}
	if got := RerankRemoteBlocked(); got != 0 {
		t.Fatalf("REMOTE=1 时不应累计被拦计数，实际 %d", got)
	}
}
