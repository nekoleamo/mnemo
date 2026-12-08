package retrieve

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestNoteStateTag 机器自动接受的笔记在渲染里能标出来（默认关）。
//
// 这条守的是**两条渲染路径都要问同一个开关**：注入块有自己的渲染器
// （`cmd/mnemo/inject.go` 的 renderInject，不走 refOf），只改一处会出现
// "recall 里看得见待核、注入里看不见" —— 而注入才是模型每轮真正读到的那段。
func TestNoteStateTag(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddNote(store.Note{Project: "*", Kind: "gotcha", State: "provisional",
		Text: "沙箱里跑构建必须走 sandbox.sh 而不是直接 pnpm build"})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := New(db).hydrateNotes(context.TODO(), []int64{id}, 200)
	if err != nil {
		t.Fatal(err)
	}
	h := hits[NoteSessionID(id)]
	if !h.Provisional {
		t.Fatal("state=provisional 的笔记应带 Provisional 标记")
	}
	if strings.Contains(refOf(h), "待核") {
		t.Fatalf("默认关时不该加标记：%q", refOf(h))
	}
	t.Setenv("MNEMO_NOTE_STATE_TAG", "1")
	if !strings.Contains(refOf(h), "(待核)") {
		t.Fatalf("打开后应加 (待核)：%q", refOf(h))
	}
	// 人核过的笔记（accepted）永远不加
	ok2, err := db.AddNote(store.Note{Project: "*", Kind: "gotcha", State: "accepted", Text: "人核过的结论"})
	if err != nil {
		t.Fatal(err)
	}
	hits2, err := New(db).hydrateNotes(context.TODO(), []int64{ok2}, 200)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(refOf(hits2[NoteSessionID(ok2)]), "待核") {
		t.Fatal("accepted 笔记不该被标待核")
	}
}
