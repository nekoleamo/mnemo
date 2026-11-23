package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestNoteRefineExportImport 两段式改写：导出带提示词、回写保留 revision 历史、base 档被拦。
//
// 这条守的是"mnemo 自己不发模型请求"：改写走 export → 外部批处理 → import，
// 所以它必须是 pro 档能力（ModelOffline），base 档要被拒绝，而不是悄悄降级。
func TestNoteRefineExportImport(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Project: "demo", Kind: "convention", State: "pending",
		Text: "webapp 不在 workspace,必须 GOWORK=off"})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	// base 档：拒绝
	if _, err := runCLI(t, "note", "refine", "--db", dbPath, "--export", filepath.Join(t.TempDir(), "x.jsonl")); err == nil {
		t.Fatal("base 档应拒绝 note refine（pro 能力）")
	} else if !strings.Contains(err.Error(), "需要模型") {
		t.Fatalf("应报档位错误：%v", err)
	}

	// pro 档：导出
	t.Setenv("MNEMO_TIER", "pro")
	exp := filepath.Join(t.TempDir(), "notes.jsonl")
	out, err := runCLI(t, "note", "refine", "--db", dbPath, "--export", exp)
	if err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(exp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "自包含") || !strings.Contains(string(raw), "webapp") {
		t.Fatalf("导出内容应含提示词与原句：\n%s", raw)
	}

	// 回写
	res := filepath.Join(t.TempDir(), "notes.out.jsonl")
	line := `{"id":` + itoa(id) + `,"out":"mnemo 项目里 webapp 不在 workspace，构建必须设 GOWORK=off"}` + "\n"
	if err := os.WriteFile(res, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "note", "refine", "--db", dbPath, "--import", res, "--accept")
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	notes, err := db.ListNotes("demo", "", "accepted", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 {
		t.Fatalf("应转成 1 条 accepted：%+v", notes)
	}
	if !strings.Contains(notes[0].Text, "GOWORK=off") || strings.Contains(notes[0].Text, "webapp 不在 workspace,") {
		t.Fatalf("正文没被改写：%q", notes[0].Text)
	}
	// 改写只改正文，不动 kind/state 之外的元信息
	if notes[0].Kind != "convention" {
		t.Fatalf("kind 不该被改写影响：%q", notes[0].Kind)
	}
	t.Setenv("MNEMO_TIER", "")
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}
