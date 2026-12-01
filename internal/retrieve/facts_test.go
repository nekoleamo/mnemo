package retrieve

import (
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestFactLaneOffByDefault 事实路默认必须完全关闭（`MNEMO_PRIOR_FACT=0`）。
//
// 为什么这条要守：注入里出现"未复核的结论"是产品形态变化，而实测（§139）它
// **净负**（会话命中 45/58 → 43/58、字节 1079 → 868，且召回的结论只有 ~24% 来自真值会话）。
// 默认值一旦漂了就等于悄悄改了注入内容。
func TestFactLaneOffByDefault(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := New(db)
	t.Setenv("MNEMO_PRIOR_FACT", "")
	if got := r.factHits(t.Context(), "覆盖率打分默认多少", ""); len(got) != 0 {
		t.Fatalf("默认必须关闭，得到 %v", got)
	}
	// 权重 >0 但库内没建事实向量：静默返回空（增强通道失败不能拖垮召回）
	t.Setenv("MNEMO_PRIOR_FACT", "0.3")
	if got := r.factHits(t.Context(), "覆盖率打分默认多少", ""); len(got) != 0 {
		t.Fatalf("没有向量时应静默为空，得到 %v", got)
	}
}

// TestFactSessionIDPrefix 事实伪会话 id 必须能被识别/还原（hydrate 与 isPseudoID 依赖它）。
func TestFactSessionIDPrefix(t *testing.T) {
	sid := FactSessionID(42)
	if sid != "fact:42" || factID(sid) != 42 {
		t.Fatalf("id 编解码不一致：%q → %d", sid, factID(sid))
	}
	if !isPseudoID(sid) {
		t.Fatal("fact: 应被认成伪会话（否则 hydrate 会把它当真实会话去查 events）")
	}
	if factID("note:42") != 0 {
		t.Fatal("别的前缀不该被当事实")
	}
}
