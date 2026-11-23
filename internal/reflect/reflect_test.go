package reflect

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

func newDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root, enabled) VALUES ('pi','jsonl','/tmp',1)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedSession(t *testing.T, db *store.DB, sid, title, text string) {
	t.Helper()
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES (?, 'pi','pi','/tmp/demo', 1750000000000, ?, 3)`, sid, title); err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(text, "|") {
		if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
			VALUES (?, ?, 1750000000000, 'assistant', 'turn', ?, ?, ?)`, sid, i, line, line, sid+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
}

// TestBuildFollowsCitationChain 过程证据必须沿**引用链**来（笔记的 source_session、页的成员会话），
// 而不是"词面沾边的会话"。
//
// 这条守的是实测踩过的坑：问"为什么把那个上下文检索服务下线"，
// 词面召回给的是 web_search 402 和 429 限流那两次会话（都有"服务"两个字），
// 真正相关的会话（页的成员）根本不在里面。
func TestBuildFollowsCitationChain(t *testing.T) {
	db := newDB(t)
	seedSession(t, db, "s-real", "记忆系统重新梳理", "结论:检索服务两端退役卸载|文件:/tmp/a.go")
	seedSession(t, db, "s-noise", "搜索服务返回 402 的调研", "结论:换成 anysearch|文件:/tmp/b.go")

	id, err := db.AddNote(store.Note{
		Project: "/tmp/demo", Kind: "fact", State: "accepted",
		Text:          "检索服务库已在 2026-11-03 两端退役卸载，回滚要恢复 服务数据备份",
		SourceSession: "s-real",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddPage(store.Page{
		Project: "/tmp/demo", Question: "检索服务为什么下线",
		ContentMD: "库内只有 1 个测试资源、从未主动 find，每轮多 7.4K token",
		Keywords:  "检索服务退役 下线 上下文",
		Source:    "manual", Sessions: []string{"s-real"},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := Build(context.Background(), db, "当初为什么把那个上下文检索服务下线了", Opt{K: 6, MaxBytes: 4000})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) == 0 {
		t.Fatal("应该至少有笔记证据")
	}
	var sawNote, sawPage, sawRealSession bool
	for _, it := range res.Items {
		switch it.Kind {
		case "note":
			sawNote = true
			if !strings.Contains(it.Ref, "note:") {
				t.Fatalf("笔记引用格式不对：%q", it.Ref)
			}
		case "page":
			sawPage = true
		case "session":
			if it.Session == "s-real" {
				sawRealSession = true
				// 过程证据要带提纲（结论/文件），不是一句标题
				if !strings.Contains(it.Text, "退役") && !strings.Contains(it.Text, "文件") {
					t.Fatalf("过程证据应带提纲：%q", it.Text)
				}
			}
			if it.Session == "s-noise" {
				t.Fatal("不该补进词面沾边的会话（402 那条）")
			}
		}
	}
	if !sawNote || !sawPage || !sawRealSession {
		t.Fatalf("证据不全：note=%v page=%v realSession=%v（%+v）", sawNote, sawPage, sawRealSession, res.Items)
	}
	_ = id
}

// TestBuildRespectsByteBudget 字节预算是硬约束（reflect 给人读，超了就没人读）。
func TestBuildRespectsByteBudget(t *testing.T) {
	db := newDB(t)
	long := strings.Repeat("结论:这条结论很长，用来测试字节预算是否真的被遵守。", 40)
	seedSession(t, db, "s1", "长会话", long)
	if _, err := db.AddNote(store.Note{
		Project: "/tmp/demo", Kind: "fact", State: "accepted",
		Text:          "很长的一条笔记：" + strings.Repeat("细节", 400),
		SourceSession: "s1",
	}); err != nil {
		t.Fatal(err)
	}
	res, err := Build(context.Background(), db, "这条结论是什么", Opt{K: 5, MaxBytes: 400})
	if err != nil {
		t.Fatal(err)
	}
	if res.Bytes > 400 {
		t.Fatalf("超出字节预算：%d > 400", res.Bytes)
	}
}

// TestRenderHasCitationsAndCaution 渲染必须带引用，并且明确"这是记录不是结论"。
func TestRenderHasCitationsAndCaution(t *testing.T) {
	res := &Result{
		Query: "为什么这么定",
		Items: []Item{
			{Kind: "note", Ref: "[note:12]", Title: "结论 A", Text: "正文 A", TS: 1750000000000},
			{Kind: "session", Ref: "[sess:01a0000f]", Title: "会话 B", Text: "提纲 B", TS: 1750000000000},
		},
	}
	out := Render(res)
	for _, want := range []string{"[note:12]", "[sess:01a0000f]", "结论（笔记", "过程（哪几次对话", "不是系统的结论"} {
		if !strings.Contains(out, want) {
			t.Fatalf("渲染缺 %q：\n%s", want, out)
		}
	}
}

// TestBuildEmptyExplainsWhy 空结果要说明原因（"没查到"与"库是空的"不是一回事）。
func TestBuildEmptyExplainsWhy(t *testing.T) {
	db := newDB(t)
	res, err := Build(context.Background(), db, "库里根本没有的词zzq", Opt{K: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 0 || res.Empty == "" {
		t.Fatalf("空结果应带原因：%+v", res)
	}
}

// TestPickFacts 事实层的三道判据：≥2 个 bigram、最多 3 条、新的优先。
//
// 为什么闸设在 2：1 个 bigram 能对上的是"必须/什么/配置"这类泛词，
// 那种命中等于没说（与 §74 摘要闸同一条教训）。
func TestPickFacts(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = db.UpsertFacts([]store.Fact{
		{Project: "p", Subject: "沙箱构建", Claim: "构建必须走 local/sandbox-run.sh"},
		{Project: "p", Subject: "沙箱构建", Claim: "构建改走 pnpm build"}, // 取代上一条
		{Project: "p", Subject: "记忆库选型", Claim: "选 mnemo 而不是自建索引"},
		{Project: "p", Subject: "必须", Claim: "必须做点什么"}, // 只共享泛词
		{Project: "p", Subject: "无关主题", Claim: "完全不相干的一句话"},
	})
	if err != nil {
		t.Fatal(err)
	}

	tokens := tokenSet(store.Bigrams(store.Normalize("沙箱里跑构建脚本总失败怎么办")))
	got := pickFacts(db, "", tokens, 3)
	if len(got) == 0 {
		t.Fatal("应挑出沙箱构建那条 active 事实")
	}
	if got[0].Kind != "fact" || !strings.Contains(got[0].Ref, "fact:") {
		t.Fatalf("Kind/Ref 不对：%+v", got[0])
	}
	// 新旧语义：挑到的必须是**当前 active** 的（pnpm build），不是被取代的那条
	if !strings.Contains(got[0].Text, "pnpm build") {
		t.Fatalf("应挑到 active 的新事实：%+v", got[0])
	}
	for _, it := range got {
		if strings.Contains(it.Text, "sandbox-run.sh") {
			t.Fatalf("被取代的旧事实不该出现在 active 里：%+v", it)
		}
	}
	// 只共享泛词/完全无关的不该进来
	for _, it := range got {
		if strings.Contains(it.Title, "必须") || strings.Contains(it.Title, "无关主题") {
			t.Fatalf("泛词/无关事实不该进结论：%+v", it)
		}
	}
	// 上限
	if len(pickFacts(db, "", tokens, 1)) > 1 {
		t.Fatal("max 参数没生效")
	}
}
