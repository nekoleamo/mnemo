package work

import (
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestTrailOneHop 父子一跳：子会话碰过的文件，父会话也要被带出来（标 via=parent）。
//
// 为什么要这条（2026-12-06）：wf 一轮工作 = 父会话（提任务）+ 若干 subagent 会话（真去改文件）。
// 只列"文件事件里出现过这个路径"的会话，父子会被当成两次不相干的工作，
// "上一轮 wf-code 那次改的文件谁最后确认过"就答不了。
func TestTrailOneHop(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: "wf", Kind: "jsonl", Root: "/tmp/wf"}); err != nil {
		t.Fatal(err)
	}
	parent, child := "01a00000000000000000000000000001", "01a00000000000000000000000000002"
	if err := db.UpsertSession(store.SessionRow{ID: parent, SourceID: "wf", Harness: "wf", Project: "/p",
		StartedAt: 1000, Title: "父：提审查任务"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(store.SessionRow{ID: child, SourceID: "wf", Harness: "wf", Project: "/p",
		StartedAt: 2000, Title: "子：真去改", ParentID: parent}); err != nil {
		t.Fatal(err)
	}
	// 子会话碰过 sandbox.sh；父会话只提要求、没碰文件
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: child, TurnIdx: 1, TS: 2000, Role: "assistant", Kind: "tool_call",
			Text: "改脚本", Path: "/repo/tools/sandbox.sh"},
		{SessionID: parent, TurnIdx: 1, TS: 1500, Role: "user", Kind: "turn", Text: "把 sandbox.sh 改一下"},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := Trail(db, "sandbox.sh", 10)
	if err != nil {
		t.Fatal(err)
	}
	var sawChild, sawParent bool
	for _, r := range rows {
		switch r.SessionID {
		case child:
			sawChild = true
			if r.Via != "" {
				t.Fatalf("直接命中不该标 via：%+v", r)
			}
		case parent:
			sawParent = true
			if r.Via != "parent" {
				t.Fatalf("父会话应标 via=parent（子是直接命中，父是一跳来的）：%+v", r)
			}
			// 父会话只提要求、没碰文件：照实列出来，Events=0（渲染成"未直接碰过"）。
			// 不列反而更糟：读的人会以为"这一轮只有子会话干过活"。
			if r.Events != 0 {
				t.Fatalf("这条夹具里父会话没碰文件，Events 应为 0：%+v", r)
			}
		}
	}
	if !sawChild {
		t.Fatalf("直接命中的子会话没列出来：%+v", rows)
	}
	if !sawParent {
		t.Fatalf("父子一跳没生效（父会话没被带出来）：%+v", rows)
	}
}
