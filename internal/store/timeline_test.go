package store

import (
	"testing"
	"time"
)

// TestTimelineMergesAndFilters 时间线：三种来源合并按时间倒序、按范围与项目过滤。
func TestTimelineMergesAndFilters(t *testing.T) {
	db := newNoteDB(t)
	now := time.Now()
	day := int64(24 * time.Hour / time.Millisecond)
	mk := func(offset int64, title string) int64 { return now.UnixMilli() - offset*day }

	// 笔记：accepted 与 provisional 要出现，rejected/superseded 不出现
	mustNote := func(state, text, proj string, at int64) {
		if _, err := db.AddNote(Note{Project: proj, Scope: "local", Kind: "decision",
			State: state, Text: text}); err != nil {
			t.Fatalf("AddNote: %v", err)
		}
		db.w.Exec(`UPDATE notes SET created_at = ? WHERE text = ?`, at, text)
	}
	mustNote("accepted", "构建必须走沙箱工具", "mnemo", mk(0, ""))
	mustNote("provisional", "半信半疑的一条", "mnemo", mk(1, ""))
	mustNote("rejected", "被拒绝的不该出现", "mnemo", mk(1, ""))
	mustNote("accepted", "别的项目的", "other", mk(1, ""))

	rows, err := db.Timeline(now.UnixMilli()-3*day, now.UnixMilli(), "", 10)
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	var texts []string
	for _, r := range rows {
		texts = append(texts, r.Title)
	}
	for _, want := range []string{"构建必须走沙箱工具", "半信半疑的一条", "别的项目的"} {
		if !containsStr(texts, want) {
			t.Fatalf("缺 %q：%v", want, texts)
		}
	}
	if containsStr(texts, "被拒绝的不该出现") {
		t.Fatalf("rejected 笔记不该进时间线：%v", texts)
	}
	// 倒序
	for i := 1; i < len(rows); i++ {
		if rows[i].At > rows[i-1].At {
			t.Fatalf("不是按时间倒序：%+v", rows)
		}
	}
	// 项目过滤
	rows, err = db.Timeline(now.UnixMilli()-3*day, now.UnixMilli(), "mnemo", 10)
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	for _, r := range rows {
		if r.Project != "mnemo" {
			t.Fatalf("项目过滤失效：%+v", r)
		}
	}
	// 范围过滤：只取最近 12 小时
	rows, err = db.Timeline(now.UnixMilli()-day/2, now.UnixMilli(), "", 10)
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	if len(rows) != 1 || rows[0].Title != "构建必须走沙箱工具" {
		t.Fatalf("范围过滤不对：%+v", rows)
	}
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
