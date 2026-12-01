package store

import (
	"math"
	"testing"

	"github.com/nekoleamo/mnemo/internal/vecmath"
)

// TestFactVectorsRoundTrip 事实向量的存/取必须能跨进程一致（R1 的底座）。
//
// 踩过的坑：存储布局是「4 字节 scale 头 + dim 字节 int8」，忘了减这 4 字节时
// 长度校验会把正确数据判成坏数据（实测报 "1 长度 1028 与维度 1024 不符"）。
func TestFactVectorsRoundTrip(t *testing.T) {
	db, err := Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	for i, claim := range []string{"沙箱构建要用 sandbox.sh", "覆盖率打分默认 0.5", "重排只对中文生效"} {
		if _, err := db.W().Exec(`INSERT INTO facts(project, subject, claim, state) VALUES ('mnemo', ?1, ?2, 'active')`,
			claim, claim); err != nil {
			t.Fatal(err)
		}
		_ = i
	}
	// 三条事实：向量与语义对齐（第 1 条 = e0，第 2 条 = e1）
	vecs := [][]float32{
		{1, 0, 0, 0},
		{0, 1, 0, 0},
		{0, 0, 1, 0},
	}
	rows := make([]FactVectorRow, 0, 3)
	for i, v := range vecs {
		q, sc := vecmath.QuantizeNormalized(v)
		rows = append(rows, FactVectorRow{FactID: int64(i + 1), Vec: q, Scale: sc})
	}
	if err := db.SaveFactVectors("test-model", rows, false); err != nil {
		t.Fatal(err)
	}
	set, err := db.LoadFactVectors("test-model")
	if err != nil {
		t.Fatal(err)
	}
	if set.N() != 3 || set.Dim != 4 {
		t.Fatalf("载入 %d 条 / %d 维，期望 3 条 / 4 维", set.N(), set.Dim)
	}
	top := set.Top([]float32{0, 1, 0, 0}, 0.5, 1)
	if len(top) != 1 || top[0].ID != "2" {
		t.Fatalf("按余弦应命中第 2 条，得到 %+v", top)
	}
	if math.Abs(top[0].Score-1) > 0.01 {
		t.Fatalf("同向向量余弦应为 1，得到 %.3f", top[0].Score)
	}
	// 全量重建要清掉旧模型之外的行（换模型 = 换空间，混着算没有意义）
	if err := db.SaveFactVectors("test-model2", rows[:1], false); err != nil {
		t.Fatal(err)
	}
	old, err := db.LoadFactVectors("test-model")
	if err != nil {
		t.Fatal(err)
	}
	if old.N() != 0 {
		t.Fatalf("非 partial 写入应清空整表，旧模型还剩 %d 条", old.N())
	}
	embedded, active, model, err := db.FactVectorStats()
	if err != nil {
		t.Fatal(err)
	}
	if embedded != 1 || active != 3 || model != "test-model2" {
		t.Fatalf("覆盖统计不对：embedded=%d active=%d model=%s", embedded, active, model)
	}
}

// TestFactVectorsSkipSuperseded 被取代/删掉的事实不该还能被召回（JOIN 过滤）。
func TestFactVectorsSkipSuperseded(t *testing.T) {
	db, err := Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO facts(project, subject, claim, state) VALUES ('mnemo','x','旧的结论','superseded')`); err != nil {
		t.Fatal(err)
	}
	q, sc := vecmath.QuantizeNormalized([]float32{1, 0})
	if err := db.SaveFactVectors("m", []FactVectorRow{{FactID: 1, Vec: q, Scale: sc}}, false); err != nil {
		t.Fatal(err)
	}
	set, err := db.LoadFactVectors("m")
	if err != nil {
		t.Fatal(err)
	}
	if set.N() != 0 {
		t.Fatalf("superseded 的事实不该载入，得到 %d 条", set.N())
	}
}
