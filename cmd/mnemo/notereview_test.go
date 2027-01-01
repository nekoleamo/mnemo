package main

import (
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// `note review --accepted`：抽样复核"已生效的结论还成立吗"（A3 入口）。
//
// 这一类问题不可机械判（跟"路径还在吗"不同），所以只做抽样入口：按最久没动过排序，
// 人看 yy/n/s/q。默认行为（过 pending）不能因此改变。

func TestNoteReviewAcceptedSampling(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	old, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "旧的结论：默认用 0.6B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", Text: "新的结论：默认用 4B 模型"})
	if err != nil {
		t.Fatal(err)
	}
	// 把旧的推到 100 天前，新的留在今天：抽样要按"最久没动过"排
	hundredDaysAgo := time.Now().Add(-100 * 24 * time.Hour).UnixMilli()
	if _, err := db.W().Exec(`UPDATE notes SET created_at = ?1, updated_at = ?1 WHERE id = ?2`, hundredDaysAgo, old); err != nil {
		t.Fatal(err)
	}

	// --dry 只列候选，不动库
	out, err := runCLI(t, "note", "review", "--accepted", "--older-than", "90d", "--dry", "--db", dbPath)
	if err != nil {
		t.Fatalf("--dry: %v\n%s", err, out)
	}
	if !strings.Contains(out, "0.6B") {
		t.Fatalf("90 天没动过的结论该被抽到：\n%s", out)
	}
	if strings.Contains(out, "4B") {
		t.Fatalf("今天的结论不该被抽到：\n%s", out)
	}

	// y = 还是对的：不改库
	out, err = runCLIStdin(t, "y\nq\n", "note", "review", "--accepted", "--older-than", "90d", "--db", dbPath)
	if err != nil {
		t.Fatalf("review: %v\n%s", err, out)
	}
	if n, err := db.NoteByID(old); err != nil || n.State != "accepted" {
		t.Fatalf("y 不该改状态：%+v err=%v", n, err)
	}

	// n = 作废（这一条确实该淘汰时，这是唯一动作）
	out, err = runCLIStdin(t, "n\nq\n", "note", "review", "--accepted", "--older-than", "90d", "--db", dbPath)
	if err != nil {
		t.Fatalf("review: %v\n%s", err, out)
	}
	if n, err := db.NoteByID(old); err != nil || n.State != "rejected" {
		t.Fatalf("n 应把结论作废：%+v err=%v", n, err)
	}
	if n, err := db.NoteByID(fresh); err != nil || n.State != "accepted" {
		t.Fatalf("没抽到的结论不该被动：%+v err=%v", n, err)
	}
}

// TestParseSinceAcceptsDurations `--since 7d` 是帮助里写着的写法，必须真的认（六个命令共用）。
func TestParseSinceAcceptsDurations(t *testing.T) {
	now := time.Now().UnixMilli()
	for _, s := range []string{"7d", "24h", "2w"} {
		got, err := parseSince(s)
		if err != nil {
			t.Fatalf("parseSince(%q): %v", s, err)
		}
		if got <= 0 || got > now {
			t.Fatalf("parseSince(%q) = %d 不像过去的时间点", s, got)
		}
	}
	if _, err := parseSince("上个月"); err == nil {
		t.Fatal("看不懂的时间要报错")
	}
}

// 过 pending 时要把引文打出来（2026-12-04）：人判"这条结论对不对"靠的就是来源原话，
// 而 `note quote` 已经能给老笔记补上。补了不显示等于白补。
func TestNoteReviewPendingShowsQuote(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 用会话里真的一句当引文，好走"引文核过"这条分支
	var sid, quote string
	if err := db.R().QueryRow(`SELECT session_id, text FROM events WHERE length(text) > 20 LIMIT 1`).Scan(&sid, &quote); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision", State: "pending",
		SourceSession: sid, Quote: quote, Text: "构建一律走 sandbox"}); err != nil {
		t.Fatal(err)
	}
	out, err := runCLIStdin(t, "q\n", "note", "review", "--db", dbPath)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"引文核过", "引文：", "来源会话在"} {
		if !strings.Contains(out, want) {
			t.Fatalf("pending 复核该打 %q，实际：\n%s", want, out)
		}
	}
}
