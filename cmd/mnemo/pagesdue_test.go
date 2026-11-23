package main

import (
	"strconv"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// strconvItoi64 测试里的整数格式化。
func strconvItoi64(v int64) string { return strconv.FormatInt(v, 10) }

// TestPagesDue 派生页重算的两道闸：时间 ≥1 天 **且** 新增会话 ≥5。
//
// 只看时间 → 一整天没新会话时白算；只看新会话 → 一天来 20 个会话就反复重算，
// 簇边界和页标题跟着抖（页 id 靠成员重叠保住，但标题抖同样烦人）。
func TestPagesDue(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 从没建过 + 会话数 < 阈值 → 不建（fixture 只有 1 个会话）
	if pagesDue(db) {
		t.Fatal("会话太少时不该建派生页")
	}
	// 补到 5 个会话 → 首次该建
	for _, sid := range []string{"pd-1", "pd-2", "pd-3", "pd-4"} {
		if err := db.UpsertSession(store.SessionRow{ID: sid, SourceID: "pi", Harness: "pi", Project: "/tmp/p", StartedAt: 100}); err != nil {
			t.Fatal(err)
		}
	}
	if !pagesDue(db) {
		t.Fatal("够会话数时首次应建")
	}

	// 刚建过 → 不到期（哪怕有新会话）
	now := time.Now().UnixMilli()
	if err := db.MetaSet("pages_built_at", strconvItoi64(now)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if err := db.UpsertSession(store.SessionRow{ID: "pd-new-" + string(rune('a'+i)), SourceID: "pi", Harness: "pi",
			Project: "/tmp/p", StartedAt: now + 1}); err != nil {
			t.Fatal(err)
		}
	}
	if pagesDue(db) {
		t.Fatal("刚建过不该重算")
	}
	// 时间过了 2 天 + 有 ≥5 个新会话 → 到期
	if err := db.MetaSet("pages_built_at", strconvItoi64(time.Now().Add(-48*time.Hour).UnixMilli())); err != nil {
		t.Fatal(err)
	}
	if !pagesDue(db) {
		t.Fatal("过了间隔且有新会话应重算")
	}
}
