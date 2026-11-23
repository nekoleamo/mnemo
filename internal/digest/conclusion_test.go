package digest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// newConclusionDB 造一个能放若干条 assistant 回复的库。
func newConclusionDB(t *testing.T, title string, turns ...string) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/tmp/proj', 100, ?, ?)`, title, len(turns)); err != nil {
		t.Fatal(err)
	}
	rows := make([]store.EventRow, 0, len(turns)*2)
	for i, t := range turns {
		rows = append(rows,
			store.EventRow{SessionID: "s1", TurnIdx: i * 2, TS: int64(100 + i), Role: "user", Kind: "turn", Text: "继续"},
			store.EventRow{SessionID: "s1", TurnIdx: i*2 + 1, TS: int64(101 + i), Role: "assistant", Kind: "turn", Text: t},
		)
	}
	if _, err := db.InsertEvents(rows); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestConclusionsAppendDecisionSentence 末行首行**不动**，只把"像结论的那句"追加在后面：
// 注入只读前 120 rune（事实锚点），reflect 摘要与模型写页读整段（要"为什么"）。
//
// 这条守的是实测（2026-11-27，3 次取中位）：任何"把首句换掉"的做法都掉事实命中 ——
// 全面按结论标记挑 33/60→5/60、只换回执行 33/20、en-80 会话命中 48→47。
func TestConclusionsAppendDecisionSentence(t *testing.T) {
	db := newConclusionDB(t, "代理端口切回 10808",
		"结论：代理端口改回 10808 的原因是新节点在 10809 不支持 CONNECT。",
		"已提交并推送：`8583195` 2 文件 +3 −3，已推到唯一远端，工作区 0 项变更。",
	)
	got := conclusions(db, "s1", "代理端口切回 10808")
	if len(got) < 2 {
		t.Fatalf("首行该保留 + 追加一句结论：%q", got)
	}
	if !strings.Contains(got[0], "8583195") {
		t.Fatalf("首行必须保留（事实锚点）：%q", got)
	}
	if !strings.Contains(strings.Join(got[1:], " "), "10809") {
		t.Fatalf("该把带结论标记的那句追加在后面：%q", got)
	}
}

// TestConclusionsKeepGoodFirstLine 首行不是回执时也不能被替掉（末行首行口径是事实锚点）。
func TestConclusionsKeepGoodFirstLine(t *testing.T) {
	db := newConclusionDB(t, "库体积",
		"根因是 bigram 只活在 contentless 索引里。",
		"去掉 text_bigram 列省了 133 MB，全量评测集一条不掉。",
	)
	got := conclusions(db, "s1", "库体积")
	if len(got) == 0 || !strings.Contains(got[0], "133 MB") {
		t.Fatalf("首句不该被换掉：%q", got)
	}
}

// TestConclusionsSkipTablesAndFences 表格行、代码块、标题行不能当追加句
// （它们是"从上下文里抄出来的一句"，不是结论）。
//
// 首行是旧口径、原样保留：真库里首行是排版的情况实测 0%（571 张卡全是句子），
// 所以不为它加特例，只保证"追加句"这一段干净。
func TestConclusionsSkipTablesAndFences(t *testing.T) {
	db := newConclusionDB(t, "库体积",
		"真正的结论是：去掉 text_bigram 列省了 133 MB。",
		"## 结论\n| 项 | 结果 |\n|---|---|\n| 体积 | 583 MB |\n```sql\nDROP TABLE x;\n```",
	)
	got := conclusions(db, "s1", "库体积")
	if len(got) < 2 {
		t.Fatalf("首行保留 + 追加一句真结论：%q", got)
	}
	// 追加的那句不许是表格/代码/标题（首行是历史口径，原样保留）
	for _, s := range got[1:] {
		if strings.Contains(s, "|") || strings.HasPrefix(s, "#") || strings.Contains(s, "DROP TABLE") {
			t.Fatalf("表格/代码/标题不该当追加句：%q", s)
		}
	}
	if !strings.Contains(got[1], "133 MB") {
		t.Fatalf("该追加那句真结论：%q", got)
	}
}

// TestConclusionsFallbackToFirstLine 一句像结论的都没有时只有首行口径，
// 不能让卡片这一栏变空 —— 注入与 reflect 摘要都靠它。
func TestConclusionsFallbackToFirstLine(t *testing.T) {
	db := newConclusionDB(t, "随便聊聊",
		"嗯。",
		"哈哈好的我知道了你继续吧我这边没问题呀",
	)
	got := conclusions(db, "s1", "随便聊聊")
	if len(got) == 0 {
		t.Fatal("没有标记句时该保留首行口径，而不是返回空")
	}
	if !strings.Contains(got[0], "继续吧") {
		t.Fatalf("该保留末尾回复的首行：%q", got[0])
	}
}

// TestSplitSentencesKeepsVersionNumbers 版本号/小数点不该被切成两句话。
func TestSplitSentencesKeepsVersionNumbers(t *testing.T) {
	got := splitSentences("检索服务升到 0.8.5 修好了。下一步看 daemon。")
	if len(got) != 2 {
		t.Fatalf("应切成 2 句，得到 %d：%q", len(got), got)
	}
	if !strings.Contains(got[0], "0.8.5") {
		t.Fatalf("版本号被切坏了：%q", got[0])
	}
}

// TestConclusionsLongSentenceLosesToFit 追加句里，短结论要赢长流水账
// （注入只读结论段前 120 rune，长句等于把后面内容挤出窗口）。
func TestConclusionsLongSentenceLosesToFit(t *testing.T) {
	long := "这次的过程比较曲折，我先是检查了目录结构，然后对比了两份配置，接着跑了一遍体检脚本，" +
		"又翻了三份笔记，最后确认其实什么都没坏，只是我误判了那句话的意思。"
	db := newConclusionDB(t, "体检",
		"根因是代理上游节点挂了，与本地配置无关。",
		long,
	)
	got := conclusions(db, "s1", "体检")
	if len(got) < 2 {
		t.Fatalf("应该有追加句：%q", got)
	}
	if !strings.Contains(got[1], "根因") {
		t.Fatalf("追加的该是短结论，不是长流水账：%q", got)
	}
}
