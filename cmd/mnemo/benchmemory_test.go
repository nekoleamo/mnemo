package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// `bench memory`：记忆层的判据集 —— 三个口径（该召回/该淘汰/该被 verify 挑出来）。
//
// 为什么值得单测：这三个数以后是所有"错误记忆"调优的依据（stale 降权、注入加元数据、
// 引文门槛收紧），口径算错一次，后面每一次对比都是错的。

func TestBenchMemoryThreeAxes(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	good, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision",
		Text: "沙箱外跑构建会污染宿主，一律走 sandbox-run.sh"})
	if err != nil {
		t.Fatal(err)
	}
	// 一条已过期的结论：字面上照样能匹配，但它不该再被召回
	old, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision",
		Text: "沙箱外跑构建没关系，直接跑就行"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateNote(old, store.NotePatch{State: "superseded"}); err != nil {
		t.Fatal(err)
	}
	// 一条来源会话没了的结论：verify 应挑出 orphan
	orphan, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision",
		Text: "这条结论的来源会话已经被忘了", SourceSession: "01gone-gone"})
	if err != nil {
		t.Fatal(err)
	}

	set := filepath.Join(t.TempDir(), "memory.jsonl")
	lines := []string{
		`{"expect":"hit","q":"沙箱外跑构建怎么办","ref":"note:` + itoa(good) + `","why":"正确结论要能被用上"}`,
		`{"expect":"miss","q":"沙箱外跑构建没关系吗","ref":"note:` + itoa(old) + `","why":"已作废的结论不许再召回"}`,
		`{"expect":"issue","note_id":` + itoa(orphan) + `,"code":"orphan","why":"来源没了要能自动挑出来"}`,
	}
	if err := os.WriteFile(set, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "bench", "memory", "--db", dbPath, "--set", set, "--json")
	if err != nil {
		t.Fatalf("bench memory: %v\n%s", err, out)
	}
	var got struct {
		HitsN         int      `json:"hits_n"`
		Hit1          int      `json:"hit1"`
		Hit8          int      `json:"hit8"`
		MissN         int      `json:"miss_n"`
		Discriminated int      `json:"discriminated"`
		IssuesN       int      `json:"issues_n"`
		IssuesHit     int      `json:"issues_hit"`
		Accepted      int      `json:"accepted"`
		Orphan        int      `json:"orphan"`
		Misses        []string `json:"misses"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out[strings.Index(out, "{"):])), &got); err != nil {
		t.Fatalf("JSON 不可解析：%v\n%s", err, out)
	}
	if got.HitsN != 1 || got.Hit8 != 1 {
		t.Fatalf("hit 口径不对（分母应为 hit 题数）：%+v", got)
	}
	if got.MissN != 1 || got.Discriminated != 1 {
		t.Fatalf("miss 口径不对（已作废的结论不该被召回）：%+v", got)
	}
	if got.IssuesN != 1 || got.IssuesHit != 1 {
		t.Fatalf("verify 应挑出那条 orphan：%+v", got)
	}
	if got.Orphan < 1 || got.Accepted == 0 {
		t.Fatalf("孤儿率要能量出来：%+v", got)
	}
}

// TestBenchMemoryRejectsBadSet 题集写错要说清哪一行错（否则调参时会以为是实现坏了）。
func TestBenchMemoryRejectsBadSet(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	set := filepath.Join(t.TempDir(), "bad.jsonl")
	if err := os.WriteFile(set, []byte(`{"expect":"hit"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "memory", "--db", dbPath, "--set", set)
	if err == nil || !strings.Contains(err.Error(), "必须带 q 与 ref") {
		t.Fatalf("缺字段应报清楚：%v\n%s", err, out)
	}
	if err := os.WriteFile(set, []byte("{不是 JSON}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI(t, "bench", "memory", "--db", dbPath, "--set", set); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
}

// TestBenchMemoryGenDeterministic 造题器必须**可复现**：同一份库跑两遍，题集逐字节一致。
//
// 为什么这条是它的立身之本：它存在的唯一理由是"下次能比"。用随机抽样的话，两次跑出来的
// 分母不同，掉一条分不清是代码改了还是抽样抖了（外部集 LME cat1 就吃过这个亏：n=60 时 @1=17、
// n=282 时 77，同一份代码）。
func TestBenchMemoryGenDeterministic(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision",
			Text: "第 " + itoa(int64(i)) + " 条结论：构建一律走 sandbox-run.sh，不要直跑宿主"}); err != nil {
			t.Fatal(err)
		}
	}
	bad, err := db.AddNote(store.Note{Project: "mnemo", Kind: "decision",
		Text: "已被推翻的结论：构建直接跑宿主没问题"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateNote(bad, store.NotePatch{State: "rejected"}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	for _, out := range []string{a, b} {
		if o, err := runCLI(t, "bench", "memory-gen", "--db", dbPath, "--out", out, "--hit", "3", "--miss", "1"); err != nil {
			t.Fatalf("memory-gen: %v\n%s", err, o)
		}
	}
	ca, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := os.ReadFile(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(ca) != string(cb) {
		t.Fatalf("两次输出不一致（抽样不是确定性的）：\n%s\n---\n%s", ca, cb)
	}
	// 三类题都要有：hit 从 accepted 来、miss 从 rejected 来
	var hit, miss int
	for _, line := range strings.Split(strings.TrimSpace(string(ca)), "\n") {
		var mc struct {
			Expect string `json:"expect"`
		}
		if err := json.Unmarshal([]byte(line), &mc); err != nil {
			t.Fatalf("题集行不是合法 JSON：%v（%s）", err, line)
		}
		switch mc.Expect {
		case "hit":
			hit++
		case "miss":
			miss++
		}
	}
	if hit != 3 || miss != 1 {
		t.Fatalf("抽到的条数不对：hit=%d miss=%d\n%s", hit, miss, ca)
	}
}
