package retrieve

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestVectorGateKeepsParaphrase 向量路的人话闸门（synthEligible）不能把复述类问题挡在门外。
//
// 为什么值得一条用例锁住：pro 档向量层是复述类召回**唯一**的真解
// （新口径实测 13/22/35 → 21/44/52）。闸门本来是为"随机串别给我瞎比余弦"设计的，
// 但如果哪天有人把阈值往严里调（比如为了省 embedding 调用），最先被砍掉的
// 就是"换个说法"的长句 —— 而它恰恰是产品口号「我以前是不是问过这个」的主形态。
// 这种退化在评测里只表现为"复述掉几条"，很容易被当成噪声放过，所以要一条直接对着闸门的断言。
func TestVectorGateKeepsParaphrase(t *testing.T) {
	const path = "../../bench/golden/paraphrase-60.jsonl"
	f, err := os.Open(path)
	if err != nil {
		t.Skipf("没有评测集 %s（%v），跳过闸门回归", path, err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	total, passed := 0, 0
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var row struct {
			Q    string `json:"q"`
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("评测集格式变了：%v", err)
		}
		if row.Q == "" {
			continue
		}
		total++
		if synthEligible(store.Normalize(row.Q), 6, 2) {
			passed++
			continue
		}
		t.Errorf("复述题被向量人话闸门挡掉了（pro 档会静默失去这条通道）：%q", row.Q)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if total < 50 {
		t.Fatalf("只读到 %d 条复述题，评测集被换掉了？", total)
	}
	t.Logf("复述题 %d 条，通过闸门 %d 条", total, passed)
}

// TestVectorGateRejectsNoise 反向：真正的噪声不该走向量（每次 embedding 25~40 ms，且随机串的
// 最近邻毫无意义 —— 这层闸门就是为此存在的）。
func TestVectorGateRejectsNoise(t *testing.T) {
	for _, q := range []string{"x", "zzq123", "a b"} {
		if synthEligible(store.Normalize(q), 6, 2) {
			t.Errorf("噪声查询 %q 不该通过人话闸门", q)
		}
	}
}

// TestVectorLaneSkipsIdentifierShaped 向量路的形状门：精确标识符型查询不该调 embedding。
//
// 依据（§60）：把向量权重从 2.4 提到 4.0，复述 @1 20→26，但没这道门时 needles @1
// 从 669 掉到 419 —— 掉的正是路径/报错行/命令这类"逐字命中"的查询：它们的答案不在
// 语义邻近里，向量只会把长得像的会话拉上来。同一道门（rank.SkipDeep）在 `--deep` 上
// 已经验过（§57），这条用例把"它也罩住向量路"固定下来。
//
// 附带收益：这类查询不再付 25 ms 的 embedding —— needles 的 p50/p95 实测 33/80 → 21/55 ms。
func TestVectorLaneSkipsIdentifierShaped(t *testing.T) {
	db := newDB(t)
	seedVectors(t, db)
	t.Setenv("MNEMO_EMBED_MODEL", "test-model")
	t.Setenv("MNEMO_TIER", "pro") // pro 档默认开向量
	if _, err := db.W().Exec(`INSERT INTO meta(key,value) VALUES('tier','pro')
		ON CONFLICT(key) DO UPDATE SET value='pro'`); err != nil {
		t.Fatal(err)
	}

	skip := []string{
		"~/.pi/agent/tools/sandbox.sh",                // 路径
		"ERROR: cannot find module 'yaml' at line 42", // 报错行
		"go test ./internal/store -run TestForget",    // 命令行
		"internal/retrieve/vector.go:121",             // 文件:行号
	}
	for _, q := range skip {
		emb := &stubEmbedder{vec: []float32{1, 0}}
		r := New(db)
		r.SetEmbedder(emb)
		if _, _, err := r.Recall(context.Background(), q, Options{Limit: 8, Snippet: 80, Mode: "recall"}); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if emb.calls != 0 {
			t.Fatalf("精确标识符型查询 %q 不该走向量路（实测 needles @1 会掉），实际调了 %d 次", q, emb.calls)
		}
	}

	// 反向：一句人话照走（复述类是这条路的唯一目标）
	emb := &stubEmbedder{vec: []float32{1, 0}}
	r := New(db)
	r.SetEmbedder(emb)
	if _, _, err := r.Recall(context.Background(), "上次那个构建脚本是怎么在沙箱里跑起来的", Options{Limit: 8, Snippet: 80, Mode: "recall"}); err != nil {
		t.Fatal(err)
	}
	if emb.calls == 0 {
		t.Fatal("复述类长句应走向量路")
	}
}
