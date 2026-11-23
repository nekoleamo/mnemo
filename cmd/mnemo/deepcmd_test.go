package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/deep"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// TestDeepCacheBuildThenHit 缓存全链路：预计算一次 → **把批处理脚本删掉** → 仍能深挖。
//
// 删脚本是这条测试的关键：脚本还在，就分不清"命中了缓存"还是"又调了一次模型"。
// 删掉之后还能出重排结果，只能来自 deep_cache。
func TestDeepCacheBuildThenHit(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupDeep(t, dbPath)

	// 第二个候选（重排要 ≥2 条）
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title)
		VALUES ('s-deep-cache-2','pi','pi','/tmp/other', 1789000000000, '沙箱构建另一条路')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s-deep-cache-2", TurnIdx: 1, TS: 1789000000000, Role: "assistant", Kind: "turn",
			Text: "沙箱里构建用 go build 直接跑就不会失败"},
	}); err != nil {
		t.Fatal(err)
	}
	// 让这个查询"被反复问"（deep cache 按频率挑）
	for i := 0; i < 3; i++ {
		if err := db.LogQuery(store.QueryLogRow{Mode: "recall", Q: "沙箱 构建", ResultN: 2}); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	cacheOut, err := runCLI(t, "deep", "cache", "--db", dbPath, "--min-hits", "1", "--limit", "5")
	if err != nil {
		t.Fatalf("deep cache: %v\n%s", err, cacheOut)
	}
	t.Logf("deep cache 输出：\n%s", cacheOut)

	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	n, _, err := db.DeepCacheStats()
	hs, _, rerr := retrieve.New(db).Recall(t.Context(), "沙箱 构建", retrieve.Options{Limit: 20})
	db.Close()
	if rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil || n == 0 {
		t.Fatalf("应写入缓存：n=%d err=%v", n, err)
	}
	if len(hs) < 2 {
		t.Fatalf("候选应 ≥2（否则谈不上重排）：%d", len(hs))
	}

	// 把批处理脚本弄坏：这次若真调模型就会失败并降级成"深挖重排跳过"
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	tmpl, _ := deep.Ready(db)
	db.Close()
	script := scriptPathOf(tmpl)
	if err := os.Remove(script); err != nil {
		t.Fatalf("删脚本失败：%v", err)
	}

	out, err := runCLI(t, "recall", "沙箱 构建", "--db", dbPath, "--deep")
	if err != nil {
		t.Fatalf("recall --deep（应命中缓存）：%v\n%s", err, out)
	}
	if strings.Contains(out, "深挖重排跳过") {
		t.Fatalf("删了脚本还能跑，说明没走缓存：\n%s", out)
	}
	if !strings.Contains(out, "缓存命中") {
		t.Fatalf("应明确报缓存命中（否则分不清是新算的还是复用）：\n%s", out)
	}
}

// scriptPathOf 从 llm_cmd 模板里取出脚本路径（测试用：模板形如 "python3 /tmp/x/fake.py --in {in}"）。
func scriptPathOf(tmpl string) string {
	for _, f := range strings.Fields(tmpl) {
		if strings.HasSuffix(f, ".py") {
			return filepath.Clean(f)
		}
	}
	return ""
}
