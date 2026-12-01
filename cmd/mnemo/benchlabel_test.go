package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestBenchLabelDerivesReason 给 label_issue 补 reason 的判据（D4 工程债，2026-12-01）。
//
// 要守住的是**分类本身**：`dup`/`noquery`/`gone`/`contam`/`stale` 必须能从现库里复现出来，
// 因为 `stale` 是唯一需要人复核的那一类（复检通过 = 当初的标记理由已经查不到）。
func TestBenchLabelDerivesReason(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	mk := func(sid, text string) {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title)
			VALUES (?1,'pi','pi','/tmp/p',1700000000000,'t')`, sid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.InsertEvents([]store.EventRow{
			{SessionID: sid, TurnIdx: 1, TS: 1700000000000, Role: "assistant", Kind: "turn", Text: text},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// dup2：两条会话都提到 → 不唯一
	mk("01dup0001-0000-0000-0000-000000000000", "见 plugins/mcp/server.go 那段")
	mk("01dup0002-0000-0000-0000-000000000000", "又一处 plugins/mcp/server.go")
	// unique：只有一条会话提到 → 复检通过（stale）
	mk("01uni0001-0000-0000-0000-000000000000", "报错 MISSING_EXPORT 就是这么来的")
	// noquery：真值会话在，但不提这条查询
	mk("01noq0001-0000-0000-0000-000000000000", "完全无关的一段正文")

	cases := []needle{
		{Q: "plugins/mcp/server.go", Kind: "path", Expect: "01dup0001-0000-0000-0000-000000000000", LabelIssue: true},
		{Q: "MISSING_EXPORT", Kind: "error", Expect: "01uni0001-0000-0000-0000-000000000000", LabelIssue: true},
		{Q: "analysis 不存在的词", Kind: "path", Expect: "01noq0001-0000-0000-0000-000000000000", LabelIssue: true},
		{Q: "早被删掉的会话里的词", Kind: "path", Expect: "01gone000-0000-0000-0000-000000000000", LabelIssue: true},
		{Q: "zzq不存在的负例", Kind: "nohit", LabelIssue: true},
		{Q: "不该被碰的正例", Kind: "path", Expect: "01uni0001-0000-0000-0000-000000000000"},
	}
	setPath := filepath.Join(dir, "set.jsonl")
	f, err := os.Create(setPath)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, c := range cases {
		if err := enc.Encode(c); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()

	got, err := readNeedles(setPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dup", "stale", "noquery", "gone", "stale"}
	for i, w := range want {
		reason := deriveLabelReason(db, got[i], nil)
		if cls := reasonClass(reason); cls != w {
			t.Fatalf("第 %d 条（%s）应分到 %s，得到 %s", i+1, got[i].Q, w, reason)
		}
	}

	// --apply 才写回，且非 label_issue 的条目一个字段都不该变
	if out, err := runCLI(t, "bench", "label", "--db", dbPath, "--set", setPath, "--apply"); err != nil {
		t.Fatalf("bench label --apply: %v\n%s", err, out)
	}
	after, err := readNeedles(setPath)
	if err != nil {
		t.Fatal(err)
	}
	if after[5].LabelReason != "" {
		t.Fatalf("没标 label_issue 的条目不该被写 reason: %+v", after[5])
	}
	for i := 0; i < 5; i++ {
		if !after[i].LabelIssue || after[i].LabelReason == "" {
			t.Fatalf("第 %d 条应写回 reason: %+v", i+1, after[i])
		}
	}
	if !strings.HasPrefix(after[0].LabelReason, "dup:2") {
		t.Fatalf("dup 应带上命中会话数: %s", after[0].LabelReason)
	}
	// 备份留下来了（评测集是唯一真值来源）
	if _, err := os.Stat(setPath + ".bak"); err != nil {
		t.Fatalf("应留 .bak 备份: %v", err)
	}
}
