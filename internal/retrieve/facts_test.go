package retrieve

import (
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestFactLinesOffByKnob 结论行必须能被一条环境变量彻底关掉（`MNEMO_PRIOR_FACT=0`）。
//
// R1b 默认是**开**（§140 过门后定档），所以"回滚路径"本身就是契约：
// 注入内容一变，必须先能一键回到历史行为（连 embedding 都不发）。
func TestFactLinesOffByKnob(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := New(db)
	hits := []Hit{{SessionID: "01aaa"}, {SessionID: "01bbb"}}
	t.Setenv("MNEMO_PRIOR_FACT", "0")
	if got := r.FactLines(t.Context(), "覆盖率打分默认多少", hits); len(got) != 0 {
		t.Fatalf("关掉时必须返回空，得到 %v", got)
	}
	// 开着但库里没有事实/向量：静默为空（增强通道失败不能拖垮注入）
	t.Setenv("MNEMO_PRIOR_FACT", "0.3")
	if got := r.FactLines(t.Context(), "覆盖率打分默认多少", hits); len(got) != 0 {
		t.Fatalf("没有事实时应静默为空，得到 %v", got)
	}
}

// TestFactLinesSkipsPseudo 伪会话（笔记/页/文档）不参与：结论行只给真实会话补。
func TestFactLinesSkipsPseudo(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := New(db)
	t.Setenv("MNEMO_PRIOR_FACT", "0.3")
	hits := []Hit{{SessionID: "note:12"}, {SessionID: "page:3"}, {SessionID: "fact:9"}}
	if got := r.FactLines(t.Context(), "任何问题", hits); len(got) != 0 {
		t.Fatalf("全是伪会话时不该去查事实，得到 %v", got)
	}
}
