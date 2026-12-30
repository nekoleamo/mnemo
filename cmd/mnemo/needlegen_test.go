package main

import (
	"os"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestNeedleTemplatesRegistered 域包里能写的模板名只能是本二进制实现的那些。
//
// 为什么钉：域包是数据，写错模板名（typo）会导致"这个域少了一类评测"却毫无提示。
// 宁可报错，不静默跳过。
func TestNeedleTemplatesRegistered(t *testing.T) {
	names := templateNames()
	if len(names) < 5 {
		t.Fatalf("模板太少：%v", names)
	}
	want := map[string]bool{"path": true, "title": true, "error": true, "cmd": true, "nohit": true}
	for _, n := range names {
		if !want[n] {
			t.Fatalf("多出未预期的模板 %q（新增模板要同时更新域包与测试）", n)
		}
		delete(want, n)
	}
	if len(want) != 0 {
		t.Fatalf("缺少模板：%v", want)
	}
	// 每个模板都要有说明（`bench needles --help` 与域包作者靠它）
	for n, tpl := range needleTemplates {
		if strings.TrimSpace(tpl.Desc) == "" {
			t.Fatalf("模板 %q 缺说明", n)
		}
		if tpl.Gen == nil {
			t.Fatalf("模板 %q 没有生成函数", n)
		}
	}
}

// TestVerifySetRules 污染检查的四条判据（这是评测集有效性的唯一护栏）。
func TestVerifySetRules(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// fixture 只有一个会话 —— 再造一个，才能构造"真值不唯一"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s-verify-2','pi','pi','/tmp/p', 2, '第二个会话', 1)`); err != nil {
		t.Fatal(err)
	}
	var sids []string
	rows, err := db.R().Query(`SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		sids = append(sids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}
	if len(sids) < 2 {
		t.Fatalf("fixture 会话太少：%v", sids)
	}
	// 让同一个词出现在两个会话里（真值不唯一）
	for i, sid := range sids[:2] {
		if _, err := db.InsertEvents([]store.EventRow{{
			SessionID: sid, TurnIdx: 1, TS: int64(i + 1), Role: "assistant", Kind: "turn",
			Text: "沙箱里跑构建脚本总失败",
		}}); err != nil {
			t.Fatal(err)
		}
	}

	cases := []needle{
		// 1) 普通 needle：应出现在恰好 1 个会话 —— 这里是 2 个 → 有问题
		{Q: "沙箱里跑构建脚本总失败", Kind: "path", Expect: sids[0]},
		// 2) 复述/无命中：应 0 命中 —— 这里出现了 → 有问题
		{Q: "沙箱里跑构建脚本总失败", Kind: "para", Expect: sids[0]},
		{Q: "沙箱里跑构建脚本总失败", Kind: "note_nohit"},
		// 3) 完全不存在的查询：复述集的正常情况 → 通过
		{Q: "zzq不存在的词zzq", Kind: "para", Expect: sids[0]},
		// 4) 真值是笔记（不是会话）：不按会话唯一性判定 → 通过
		{Q: "沙箱里跑构建脚本总失败", Kind: "note", Expect: "note:3"},
		// 5) 已标 label_issue 的跳过
		{Q: "沙箱里跑构建脚本总失败", Kind: "path", Expect: sids[0], LabelIssue: true},
	}
	res, err := VerifySet(db, cases, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 5 {
		t.Fatalf("label_issue 应被跳过，得到 %d 条", len(res))
	}
	byKind := map[string][]VerifyCase{}
	for _, r := range res {
		byKind[r.Kind] = append(byKind[r.Kind], r)
	}
	if byKind["path"][0].OK {
		t.Fatalf("真值不唯一应判失败：%+v", byKind["path"][0])
	}
	if byKind["para"][0].OK {
		t.Fatalf("复述集出现原句应判失败：%+v", byKind["para"][0])
	}
	if !byKind["para"][1].OK {
		t.Fatalf("真不存在的复述查询应通过：%+v", byKind["para"][1])
	}
	if !byKind["note"][0].OK {
		t.Fatalf("以笔记为真值的题不该按会话唯一性判定：%+v", byKind["note"][0])
	}
	if !byKind["note_nohit"][0].OK {
		t.Fatalf("note_nohit 应算零命中类：%+v", byKind["note_nohit"][0])
	}

	// 排除出题会话后，唯一性应恢复（多会话里只有一个是"非出题会话"）
	res2, err := VerifySet(db, []needle{{Q: "沙箱里跑构建脚本总失败", Kind: "path", Expect: sids[0]}},
		[]string{sids[1][:8]})
	if err != nil {
		t.Fatal(err)
	}
	if !res2[0].OK {
		t.Fatalf("排除出题会话后应通过：%+v", res2[0])
	}
}

// TestBenchNeedlesUsesDomainPack 生成器必须按域包的模板列表走（数据驱动，不写死五类）。
func TestBenchNeedlesUsesDomainPack(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	// 造一个只保留 nohit 模板的域包
	dir := home + "/domains"
	if err := mkdirAll(dir); err != nil {
		t.Fatal(err)
	}
	body := `apiVersion: 1
name: nohitonly
tokenizer: {mode: cjk-bigram}
extract:
  markers: [{weight: 1.0, kind: decision, words: [结论]}]
  kinds: [decision]
needles:
  templates: [nohit]
`
	if err := writeFileStr(dir+"/nohitonly.yaml", body); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir() + "/set.jsonl"
	msg, err := runCLI(t, "bench", "needles", "--db", dbPath, "--domain", "nohitonly",
		"--nohit", "3", "--paths", "5", "--titles", "5", "--errors", "5", "--cmds", "5", "--out", out)
	if err != nil {
		t.Fatalf("needles: %v\n%s", err, msg)
	}
	if !strings.Contains(msg, "模板 nohit") {
		t.Fatalf("应报告用的是域包的模板列表：\n%s", msg)
	}
	cases, err := readNeedles(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 3 {
		t.Fatalf("域包只留 nohit 时不该生成其它类，得到 %d 条", len(cases))
	}
	for _, c := range cases {
		if c.Kind != "nohit" {
			t.Fatalf("出现了未声明模板的类别 %q", c.Kind)
		}
	}

	// 域包里写了不支持的模板名 → 报错并列出可用项
	bad := strings.Replace(body, "templates: [nohit]", "templates: [不存在的模板]", 1)
	if err := writeFileStr(dir+"/badtpl.yaml", bad); err != nil {
		t.Fatal(err)
	}
	_, err = runCLI(t, "bench", "needles", "--db", dbPath, "--domain", "badtpl", "--out", t.TempDir()+"/x.jsonl")
	if err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Fatalf("未知模板应报错：%v", err)
	}
}

func mkdirAll(dir string) error { return os.MkdirAll(dir, 0o755) }

func writeFileStr(path, body string) error { return os.WriteFile(path, []byte(body), 0o644) }
