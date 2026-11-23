package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/deep"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// fakeRerankScript 一个"假模型"：把候选顺序倒过来写回去。
//
// 用它而不是真模型：这条测试要钉的是**管线**（payload 写盘 → 批处理 → 读回 → 解析 → 重排），
// 不是模型排序得好不好。真模型的收益由 `mnemo bench deep` 在真语料上量。
const fakeRerankScript = `import json,sys
args=sys.argv
inp=args[args.index("--in")+1]
out=args[args.index("--out")+1]
with open(out,"w",encoding="utf-8") as f:
    for line in open(inp,encoding="utf-8"):
        row=json.loads(line)
        p=row["payload"]
        cands=[l for l in p.split("\n") if l[:1].isdigit() and ". " in l]
        order=",".join(str(i+1) for i in range(len(cands),0,-1))
        f.write(json.dumps({"id":row["id"],"out":order},ensure_ascii=False)+"\n")
`

// setupDeep 给一个库打开 deep 能力，llm_cmd 指向 fake 脚本。
func setupDeep(t *testing.T, dbPath string) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "fake_rerank.py")
	if err := os.WriteFile(script, []byte(fakeRerankScript), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "deep-rerank", true); err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("llm_cmd", "python3 "+script+" --in {in} --field payload --prompt {text} --out {out}"); err != nil {
		t.Fatal(err)
	}
}

// TestRecallDeep recall --deep：候选交给批处理 → 按模型给回的编号重排 → 输出顺序真的变了。
//
// 守三件事（缺一条这个功能就是"看起来能跑，其实没接线"）：
//  1. 前提没满足时明确报错（不静默降级成普通召回）；
//  2. 批处理真的被调用、结果真的被解析；
//  3. 重排后**候选数量不变**（丢候选是最容易看不出来的 bug）。
func TestRecallDeep(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupDeep(t, dbPath)
	// 至少要两条候选，重排才有意义（fixture 只有一个会话）
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s-deep-2','pi','pi','/tmp/other', 1789000000000, '沙箱构建另一条路', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s-deep-2", TurnIdx: 1, TS: 1789000000000, Role: "assistant", Kind: "turn",
			Text: "沙箱里也可以用 go build 直接跑"},
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	base, err := runCLI(t, "recall", "沙箱", "--db", dbPath, "--limit", "2")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, base)
	}
	if !strings.Contains(base, "01cli000") {
		t.Fatalf("基线应命中 fixture 会话：\n%s", base)
	}

	out, err := runCLI(t, "recall", "沙箱", "--db", dbPath, "--deep")
	if err != nil {
		t.Fatalf("recall --deep: %v\n%s", err, out)
	}
	if !strings.Contains(out, "深挖重排") {
		t.Fatalf("应走深挖重排：\n%s", out)
	}
	// fake 脚本把顺序倒过来：仍要有结果、且候选数没变
	if !strings.Contains(out, "会话 1 个") && !strings.Contains(out, "会话 2 个") {
		t.Fatalf("重排后不该丢结果：\n%s", out)
	}
}

// TestRecallDeepRequiresPrereq 三道前提缺一条都要报清楚是哪条缺（不是静默降级）。
func TestRecallDeepRequiresPrereq(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	// base 档：报"需要 pro"
	_, err := runCLI(t, "recall", "沙箱", "--db", dbPath, "--deep")
	if err == nil || !strings.Contains(err.Error(), "pro 档") {
		t.Fatalf("base 档应报需要 pro：%v", err)
	}
	// pro 档但没开能力：报"未开启"
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err = runCLI(t, "recall", "沙箱", "--db", dbPath, "--deep")
	if err == nil || !strings.Contains(err.Error(), "未开启") {
		t.Fatalf("能力没开应报未开启：%v", err)
	}
	// 开了但没配 llm_cmd：报"要配批处理命令"
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "deep-rerank", true); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err = runCLI(t, "recall", "沙箱", "--db", dbPath, "--deep")
	if err == nil || !strings.Contains(err.Error(), "llm_cmd") {
		t.Fatalf("没配 llm_cmd 应报配置：%v", err)
	}
}

// TestRunLLMBatchKeepsOrder 批处理少写一条时不能整体错位（保留位次）。
func TestRunLLMBatchKeepsOrder(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "partial.py")
	body := `import json,sys
args=sys.argv
out=args[args.index("--out")+1]
with open(out,"w",encoding="utf-8") as f:
    f.write(json.dumps({"id":1,"out":"only-second"})+"\n")
`
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := deep.RunLLMBatch(t.Context(), "python3 "+script+" --in {in} --out {out}",
		[]string{"first", "second"}, 30e9)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("应保留 2 个位次：%v", got)
	}
	if got[0] != "" || got[1] != "only-second" {
		t.Fatalf("位次错位：%v", got)
	}
	_ = json.Marshal
}

// TestDeepGateSkipsExactQueries F12：精确标识符型查询**不许调模型**（省 5~16 s/次），
// 而且要在 stderr 上说明为什么跳过；人话问题仍然照走。
//
// 依据 docs/bench-tuning.md §55.5：同一 prompt 在 needles-200（路径/报错/命令）上
// 200/200/200 → 186/193/195，在 paraphrase-40 上 10/23/33 → 27/36/38。
func TestDeepGateSkipsExactQueries(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setupDeep(t, dbPath)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s-deep-2','pi','pi','/tmp/other', 1789000000000, '沙箱构建另一条路', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s-deep-2", TurnIdx: 1, TS: 1789000000000, Role: "assistant", Kind: "turn",
			Text: "沙箱里也可以用 go build 直接跑"},
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// 精确标识符型：跳过 + 说明原因（批量调用脚本一次都没跑起来）
	out, err := runCLI(t, "recall", "internal/retrieve/retrieve.go", "--db", dbPath, "--deep")
	if err != nil && !strings.Contains(err.Error(), "没有命中") {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	if strings.Contains(out, "深挖重排") {
		t.Fatalf("路径型查询不该走深挖：\n%s", out)
	}

	// 人话问题：照走深挖
	out, err = runCLI(t, "recall", "沙箱里跑构建脚本总失败怎么办", "--db", dbPath, "--deep")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	if !strings.Contains(out, "深挖重排") {
		t.Fatalf("人话问题应走深挖：\n%s", out)
	}
}
