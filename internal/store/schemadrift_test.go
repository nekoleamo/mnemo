package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestSchemaObjectsCoverFreshDB 新建库与 schema.sql 声明**完全对齐**（漂移检查的零点）。
func TestSchemaObjectsCoverFreshDB(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	miss, err := db.MissingObjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(miss) != 0 {
		var names []string
		for _, m := range miss {
			names = append(names, m.Type+" "+m.Name)
		}
		t.Fatalf("新库也不该缺对象，缺了 %d 个：%s", len(miss), strings.Join(names, ", "))
	}
	// 影子表不能混进来（手写建它们会把 FTS 索引搞坏）
	all, err := SchemaObjects()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range all {
		if strings.Contains(o.Name, "_data") || strings.Contains(o.Name, "_docsize") {
			t.Fatalf("影子表不该出现在声明清单里：%s", o.Name)
		}
	}
}

// TestRepairSchemaCreatesMissing 缺表/缺触发器/缺索引都能补回来，且补完真的能用。
//
// 守的是 2026-11-26 的事故：库里少了 session_vectors（迁移链只升级已有对象，
// 不补 schema.sql 后来新增的对象），pro 向量层静默失效，doctor 报 0 问题。
func TestRepairSchemaCreatesMissing(t *testing.T) {
	db := newEventTestDB(t)
	id := insertEvent(t, db, "s1", "turn", "补建之后这条要能被搜到")

	// 故意拆掉三个层次的各一个对象
	for _, stmt := range []string{
		`DROP TABLE session_vectors`,
		`DROP TRIGGER events_ai`,
		`DROP INDEX ix_events_path`,
	} {
		if _, err := db.W().Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	miss, err := db.MissingObjects()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range miss {
		got[m.Type+":"+m.Name] = true
	}
	for _, want := range []string{"table:session_vectors", "trigger:events_ai", "index:ix_events_path"} {
		if !got[want] {
			t.Fatalf("没检出缺失对象 %s（检出：%v）", want, got)
		}
	}

	done, err := db.RepairSchema()
	if err != nil {
		t.Fatalf("补建失败：%v", err)
	}
	if len(done) < 3 {
		t.Fatalf("应至少补 3 个对象，实际 %d", len(done))
	}
	if miss, err := db.MissingObjects(); err != nil || len(miss) != 0 {
		t.Fatalf("补完仍缺对象：%v %v", miss, err)
	}
	// 补完要真的能用：表能写、触发器能把新事件写进两张索引
	if _, err := db.W().Exec(`INSERT INTO session_vectors(session_id, seg, model, dim, vec, built_at)
		VALUES ('s1','title','m',2,x'0000803f0000803f',1)`); err != nil {
		t.Fatalf("补出来的表写不进去：%v", err)
	}
	newID := insertEvent(t, db, "s1", "turn", "触发器补建后的新事件")
	if !trgmHas(t, db, newID) {
		t.Fatal("补建的触发器没生效（新事件没进子串索引）")
	}
	// 存量事件（补建触发器之前写入的）必须还在索引里：补缺不该动已有数据
	if got := trgmContains(t, db, "补建之后"); got == 0 {
		t.Fatal("补建前写入的存量事件从子串索引里消失了")
	}
	_ = id
}
