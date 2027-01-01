package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// runCLIStdin 以"用户在终端输入"的方式跑一条命令，并喂一段 stdin。
func runCLIStdin(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := rootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

// TestNoteCLIEndToEnd note add → ls → recall → inject → edit → rm 的整条链。
// 这是 P1 的验收第 1 条：写进去的东西，命令行召回必须能命中它。
func TestNoteCLIEndToEnd(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	// 1) add：参数形式
	out, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "gotcha", "--project", "mnemo",
		"--", "沙箱里跑 pnpm build 必失败，改用 tools/sandbox.sh")
	if err != nil {
		t.Fatalf("note add: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记 #1") {
		t.Fatalf("add 应回 id:\n%s", out)
	}
	// 2) add：stdin 形式
	out, err = runCLIStdin(t, "主模型换平台时 models.json 的 provider 要显式写 thinkingFormat deepseek\n",
		"note", "add", "--db", dbPath, "--kind", "decision", "--project", "pi")
	if err != nil {
		t.Fatalf("note add (stdin): %v\n%s", err, out)
	}
	// 3) 非法 kind 必须被挡住（写入口是唯一校验点）
	if _, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "乱写", "--", "x"); err == nil {
		t.Fatal("非法 kind 应该报错")
	}
	if _, err := runCLI(t, "note", "add", "--db", dbPath, "--", "   "); err == nil {
		t.Fatal("空文本应该报错")
	}

	// 4) ls
	out, err = runCLI(t, "note", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("note ls: %v\n%s", err, out)
	}
	if !strings.Contains(out, "#1") || !strings.Contains(out, "#2") || !strings.Contains(out, "gotcha") {
		t.Fatalf("ls 输出不对:\n%s", out)
	}
	out, err = runCLI(t, "note", "ls", "--db", dbPath, "--project", "pi")
	if err != nil || strings.Contains(out, "#1") {
		t.Fatalf("项目过滤不对 (err=%v):\n%s", err, out)
	}

	// 5) recall 命中笔记（P1 验收 1）
	out, err = runCLI(t, "recall", "--db", dbPath, "沙箱里构建脚本跑不起来")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	if !strings.Contains(out, "note:1") {
		t.Fatalf("recall 没命中笔记:\n%s", out)
	}

	// 6) inject 也命中，并且笔记排在最前（P1 改动清单第 5 条）
	inj, err := runCLIStdin(t, "沙箱里跑 pnpm build 老是失败\n", "inject", "--db", dbPath)
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, inj)
	}
	if !strings.Contains(inj, "note:1") {
		t.Fatalf("inject 没带出笔记:\n%q", inj)
	}
	if i, j := strings.Index(inj, "note:1"), strings.Index(inj, "01cli000"); j >= 0 && j < i {
		t.Fatalf("笔记应排在事件会话前面:\n%s", inj)
	}

	// 7) edit 改文本 → 旧词查不到、新词查得到
	if _, err := runCLI(t, "note", "edit", "1", "--db", dbPath, "--", "构建走 tools/sandbox.sh 里的 go build"); err != nil {
		t.Fatalf("note edit: %v", err)
	}
	if out, err := runCLI(t, "recall", "--db", dbPath, "pnpm"); err != nil || strings.Contains(out, "note:1") {
		t.Fatalf("改完还命中旧文本 (err=%v):\n%s", err, out)
	}
	// 注意：单词查询（"sandbox"）不进笔记路 —— 随机串也是单个 token，
	// 笔记路靠"像人话"这道门挡噪声（合成问/LSA/向量用的是同一道）。
	if out, err := runCLI(t, "recall", "--db", dbPath, "构建脚本改走 sandbox 了吗"); err != nil || !strings.Contains(out, "note:1") {
		t.Fatalf("改完命中不了新文本 (err=%v):\n%s", err, out)
	}

	// 8) reindex 能跑（迁移/搬运后用）
	if out, err := runCLI(t, "note", "reindex", "--db", dbPath); err != nil || !strings.Contains(out, "2 条") {
		t.Fatalf("reindex: %v\n%s", err, out)
	}

	// 9) rm
	out, err = runCLI(t, "note", "rm", "1", "--db", dbPath)
	if err != nil || !strings.Contains(out, "已删除") {
		t.Fatalf("note rm: %v\n%s", err, out)
	}
	out, err = runCLI(t, "note", "ls", "--db", dbPath)
	if err != nil || strings.Contains(out, "#1 ") {
		t.Fatalf("删了还在:\n%s", out)
	}
	// 不存在的 id 只提示不报错
	if out, err := runCLI(t, "note", "rm", "999", "--db", dbPath); err != nil || !strings.Contains(out, "不存在") {
		t.Fatalf("删不存在的 id: %v\n%s", err, out)
	}
}

// TestNoteDisabledNoRegression 默认权重下把笔记路关掉与开着，事件召回必须一致：
// 笔记是"额外语料"，不能改变原有事件的排序（这是 P1 验收第 3 条的前提）。
func TestNoteDisabledNoRegression(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	base, err := runCLI(t, "recall", "--db", dbPath, "沙箱里跑构建脚本总失败")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if _, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "fact",
		"--", "沙箱里跑构建脚本总失败：先看 sandbox-guard 的档位"); err != nil {
		t.Fatalf("note add: %v", err)
	}
	t.Setenv("MNEMO_PRIOR_NOTE", "0")
	off, err := runCLI(t, "recall", "--db", dbPath, "沙箱里跑构建脚本总失败")
	if err != nil {
		t.Fatalf("recall(off): %v", err)
	}
	// 结尾那行带延迟毫秒数，逐字比会永远失败：只比命中行。
	if stripFooter(off) != stripFooter(base) {
		t.Fatalf("关掉笔记路后事件召回变了:\n--- 无笔记\n%s\n--- 关路\n%s", base, off)
	}
}

// stripFooter 去掉 recall 输出末尾那行「会话 N 个 / X B / Y ms」（延迟每次都不同）。
func stripFooter(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	kept := lines[:0]
	for _, ln := range lines {
		if strings.HasPrefix(ln, "会话 ") && strings.Contains(ln, " / ") {
			continue
		}
		kept = append(kept, ln)
	}
	return strings.Join(kept, "\n")
}

// TestNoteSupersedeAndProject 两条收口：
// ① `note edit --superseded-by` 之后这条笔记不再被召回；
// ② `recall --project X` 把同项目笔记排到别的项目前面（不隐藏）。
func TestNoteSupersedeAndProject(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	oldID, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "decision", "--project", "mnemo",
		"--", "沙箱里跑 pnpm build 必失败")
	if err != nil {
		t.Fatalf("note add: %v\n%s", err, oldID)
	}
	if _, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "decision", "--project", "mnemo",
		"--", "构建改走 tools/sandbox.sh"); err != nil {
		t.Fatalf("note add: %v", err)
	}
	if _, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "decision", "--project", "pi",
		"--", "沙箱里跑 pnpm build 会卡住"); err != nil {
		t.Fatalf("note add: %v", err)
	}

	// 项目偏向：--project mnemo 时 note:1 应当排在 note:3（pi 的）前面
	out, err := runCLI(t, "recall", "--db", dbPath, "沙箱里跑 pnpm build", "--project", "mnemo")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	i1, i3 := strings.Index(out, "note:1"), strings.Index(out, "note:3")
	if i1 < 0 || i3 < 0 || i1 > i3 {
		t.Fatalf("同项目笔记没排在前面:\n%s", out)
	}

	// --superseded-by 2：笔记 1 被笔记 2 取代 → 不再被召回
	if out, err := runCLI(t, "note", "edit", "1", "--db", dbPath, "--superseded-by", "2"); err != nil {
		t.Fatalf("note edit: %v\n%s", err, out)
	}
	out, err = runCLI(t, "note", "ls", "--db", dbPath, "--state", "superseded")
	if err != nil || !strings.Contains(out, "#1") {
		t.Fatalf("没有变成 superseded (err=%v):\n%s", err, out)
	}
	out, err = runCLI(t, "recall", "--db", dbPath, "沙箱里跑 pnpm build", "--project", "mnemo")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	// 只比命中行：末尾的 "候选 map[... note:1 ...]" 是车道计数，不是命中
	if strings.Contains(stripFooter(out), "note:1") {
		t.Fatalf("被取代的笔记不该再被召回:\n%s", out)
	}

	// --pinned 1 写进去（note ls 会带 📌）
	if out, err := runCLI(t, "note", "edit", "2", "--db", dbPath, "--pinned", "1"); err != nil {
		t.Fatalf("note edit --pinned: %v\n%s", err, out)
	}
	out, _ = runCLI(t, "note", "ls", "--db", dbPath, "--project", "mnemo")
	if !strings.Contains(out, "📌") {
		t.Fatalf("置顶标记没显示:\n%s", out)
	}
	// 非法 --pinned 值必须报错
	if _, err := runCLI(t, "note", "edit", "2", "--db", dbPath, "--pinned", "yes"); err == nil {
		t.Fatal("非法 --pinned 应该报错")
	}
	// 什么字段都不给也要报错（否则会白写一次 updated_at）
	if _, err := runCLI(t, "note", "edit", "2", "--db", dbPath); err == nil {
		t.Fatal("没有要改的字段应该报错")
	}
}

// TestDoctorReportsNotes doctor 要看得见笔记层：条数分布、缺 bigram、索引不一致。
func TestDoctorReportsNotes(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	if out, err := runCLI(t, "doctor", "--db", dbPath); err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记 0 条") {
		t.Fatalf("空笔记表也要有一行提示:\n%s", out)
	}
	if _, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "fact", "--", "沙箱里跑 pnpm build 必失败"); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记 1 条（accepted 1") {
		t.Fatalf("doctor 没报笔记条数:\n%s", out)
	}
}

// TestNoteProposeTiers 零模型提炼的落库档位：**机器抽的一律 provisional，人 accept 才 accepted**。
//
// 这条守的是"零介入但不污染召回"：
//   - 自动抽取**不直接 accepted**（2026-12-01 实测：38~138 条 auto-accepted 候选让 notes-20
//     hit@1 从 10 掉到 9 —— 一条与真值同义的机器笔记把真值挤到第 2；改半权重后回到 10/10）；
//   - provisional 权重减半参与召回（机器的结论只算半个证据），召回里能命中；
//   - pending 不进召回，等人确认；`--accept` 是批量转正的快捷方式。
func TestNoteProposeTiers(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 三档各来一条：
	//   根因 1.0（+ 具体对象）→ accepted
	//   注意 0.7 → provisional
	//   待办 0.4 / 默认 0.6 → pending
	for _, e := range []struct {
		turn             int
		ts               int64
		text, norm, hash string
	}{
		{9, 9000, "根因是沙箱里没有 HOME，导致 go build 找不到缓存目录（实测必现）", "根因是沙箱里没有 home", "hp1"},
		{10, 9100, "注意一下沙箱里的事件时间顺序，换到另一台机器上可能是乱的", "注意一下沙箱里的事件时间顺序", "hp2"},
		{11, 9200, "待办：把文档里写着的那些默认值再逐个核对一遍，别照抄", "待办把文档里写着的那些默认值再逐个核对一遍", "hp3"},
	} {
		if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
			VALUES ((SELECT id FROM sessions LIMIT 1), ?, ?, 'assistant', 'turn', ?, ?, ?)`,
			e.turn, e.ts, e.text, e.norm, e.hash); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	out, err := runCLI(t, "note", "propose", "--db", dbPath, "--limit", "5", "--max-per-session", "5")
	if err != nil {
		t.Fatalf("propose: %v\n%s", err, out)
	}
	if !strings.Contains(out, "accepted") || !strings.Contains(out, "provisional") || !strings.Contains(out, "pending") {
		t.Fatalf("propose 应报三档计数：\n%s", out)
	}
	acc, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "accepted")
	if strings.Contains(acc, "根因") {
		t.Fatalf("机器抽的候选不该自动 accepted（要人 accept）：\n%s", acc)
	}
	// 高分候选必须是 provisional，且**半权重也能被召回**
	if prov, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "provisional"); !strings.Contains(prov, "根因") {
		t.Fatalf("高分候选应进 provisional：\n%s", prov)
	}
	if recOut, err := runCLI(t, "recall", "--db", dbPath, "沙箱里没有 HOME 导致找不到缓存"); err != nil {
		t.Fatalf("recall: %v\n%s", err, recOut)
	} else if !strings.Contains(recOut, "note:") {
		t.Fatalf("provisional 笔记应能被召回（半权重）：\n%s", recOut)
	}
	// 人 accept 才转正（机器只给半票）
	ids := noteIDsByText(t, dbPath, "provisional", "根因")
	if len(ids) == 0 {
		t.Fatalf("provisional 里没找到那条高分的")
	}
	if out, err := runCLI(t, append([]string{"note", "accept", "--db", dbPath}, ids...)...); err != nil {
		t.Fatalf("note accept: %v\n%s", err, out)
	}
	if acc, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "accepted"); !strings.Contains(acc, "根因") {
		t.Fatalf("人 accept 后应转正：\n%s", acc)
	}

	// provisional 也进召回（权重减半），但 pending 不进
	prov, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "provisional")
	if !strings.Contains(prov, "注意") {
		t.Fatalf("中分候选应进 provisional：\npropose=\n%s\nls=\n%s", out, prov)
	}
	pend, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "pending")
	if !strings.Contains(pend, "待办") {
		t.Fatalf("低分候选应留 pending：\npropose=\n%s\nls=\n%s", out, pend)
	}
	id := firstPendingID(t, pend)
	recOut, err := runCLI(t, "recall", "--db", dbPath, "待办 文档 默认值")
	if err != nil {
		t.Fatalf("recall2: %v\n%s", err, recOut)
	}
	if !strings.Contains(recOut, "note:"+id) {
		// 允许别的召回路径胜出，但这条 pending 本身绝不能以 note: 身份出现
		if strings.Contains(recOut, "note:") {
			t.Logf("召回里出现了别的笔记（可接受）：\n%s", recOut)
		}
	} else {
		t.Fatalf("pending 笔记不该被召回：\n%s", recOut)
	}

	// accept 后进入召回
	if out, err := runCLI(t, "note", "accept", "--db", dbPath, id); err != nil {
		t.Fatalf("accept: %v\n%s", err, out)
	}
	if recOut, err := runCLI(t, "recall", "--db", dbPath, "待办 文档 默认值"); err != nil {
		t.Fatalf("recall3: %v\n%s", err, recOut)
	} else if !strings.Contains(recOut, "note:") {
		t.Fatalf("accept 后笔记应能被召回：\n%s", recOut)
	}

	// reject 路径：pending → rejected
	out, err = runCLI(t, "note", "propose", "--db", dbPath, "--limit", "5", "--since", "2000-01-01", "--max-per-session", "5")
	if err != nil {
		t.Fatalf("propose2: %v\n%s", err, out)
	}
	if l, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "pending"); strings.Contains(l, "#") {
		id2 := firstPendingID(t, l)
		if out, err := runCLI(t, "note", "reject", "--db", dbPath, id2); err != nil {
			t.Fatalf("reject: %v\n%s", err, out)
		}
		rej, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "rejected")
		if !strings.Contains(rej, "#") {
			t.Fatalf("rejected 列表应有内容：\n%s", rej)
		}
	}
}

// firstPendingID 从 `note ls` 的输出里取第一条 id（形如 "#63 ..."）。
func firstPendingID(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#") {
			continue
		}
		id := strings.TrimPrefix(line, "#")
		if i := strings.IndexFunc(id, func(r rune) bool { return r < '0' || r > '9' }); i > 0 {
			id = id[:i]
		}
		if id != "" {
			return id
		}
	}
	t.Fatalf("没找到 pending 笔记 id：\n%s", out)
	return ""
}

// TestInjectDropsDocTail 注入必须完全忽略文档尾部条目。
//
// 注入是对话主链路上的 800 B：放"另见文档"既挤掉真正的会话记忆，又不是它该出现的地方
// （要文档用 mnemo doc find）。这条用端到端方式钉住：打开 doc 前后，注入字节必须一致。
func TestInjectDropsDocTail(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 造一条与查询强相关的文档段
	if _, err := db.ReplaceDoc(store.Doc{
		Root: "/tmp/docs", Rel: "rule.md", Lang: "md", Bytes: 40, MTime: 1000,
	}, []store.DocChunk{{LineFrom: 1, LineTo: 2, Text: "沙箱里跑构建一律走 sandbox.sh"}}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	t.Setenv("MNEMO_DOC_TAIL", "0")
	off, err := runCLI(t, "inject", "--db", dbPath, "沙箱里跑构建")
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	t.Setenv("MNEMO_DOC_TAIL", "1")
	on, err := runCLI(t, "inject", "--db", dbPath, "沙箱里跑构建")
	if err != nil {
		t.Fatalf("inject(doc): %v", err)
	}
	if off != on {
		t.Fatalf("注入不该因为 doc 变化：\n关=%q\n开=%q", off, on)
	}
	if strings.Contains(on, "doc:") {
		t.Fatalf("注入里不该出现 doc 伪会话：%q", on)
	}
	t.Setenv("MNEMO_DOC_TAIL", "")
}

// TestMaintainPromotesNotes 维护把"被反复召回"的 provisional 笔记升成 accepted。
//
// 闭环的最后一段：机器定的档要能被"它在真问题上被用过多少次"纠正。
func TestMaintainPromotesNotes(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Project: "*", Kind: "gotcha", State: "provisional",
		Text: "沙箱里跑构建必须走 sandbox.sh"})
	if err != nil {
		t.Fatal(err)
	}
	// 三次召回都命中这条笔记（picked_ids 里是 note:<id>）
	for i := 0; i < 3; i++ {
		if _, err := db.W().Exec(`INSERT INTO query_log(ts, mode, q, result_n, bytes, latency_ms, picked_ids)
			VALUES(?1,'inject','沙箱构建',1,80,5,?2)`, time.Now().UnixMilli(), "note:"+itoa(id)); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	out, err := runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记升 accepted") {
		t.Fatalf("维护应报笔记转正：\n%s", out)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got, err := db2.ListNotes("", "", "provisional", 10); err != nil || len(got) != 0 {
		t.Fatalf("provisional 应已清空：%d（err=%v）", len(got), err)
	}
}

// TestMaintainAutoProposeNotes 维护顺手抽笔记候选：零介入下笔记不能再靠人手 promote。
//
// 守两点：① 维护里这一步真的跑（不跑就等于没接线）；② 它尊重档位 ——
// 机器抽的进 provisional（半权重进召回）、低分留 pending 等人 accept。
func TestMaintainAutoProposeNotes(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ((SELECT id FROM sessions LIMIT 1), 9, 9000, 'assistant', 'turn',
		'根因是沙箱里没有 HOME，导致 go build 找不到缓存目录（实测必现）', '根因是沙箱里没有 home', 'hp1')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain: %v\n%s", err, out)
	}
	if !strings.Contains(out, "笔记候选 +") {
		t.Fatalf("维护应顺手抽笔记候选：\n%s", out)
	}
	// 2026-12-01 起：自动抽的候选一律 provisional（半权重），不自动 accepted
	prov, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "provisional")
	if !strings.Contains(prov, "根因") {
		t.Fatalf("维护抽的候选应进 provisional：\n%s", prov)
	}
	if acc, _ := runCLI(t, "note", "ls", "--db", dbPath, "--state", "accepted"); strings.Contains(acc, "根因") {
		t.Fatalf("机器抽的不该自动 accepted：\n%s", acc)
	}
	// base 档绝不因为维护而调 embedding（增量向量那步必须空转）
	if strings.Contains(out, "向量 +") {
		t.Fatalf("base 档不该建向量：\n%s", out)
	}
}

// TestNoteLsJSON `note ls --json` 是 GUI（M1 笔记页）和外部脚本的唯一出口：
// 字段名与"空集是 []"这两条一旦松动，界面和脚本会一起炸，所以钉成契约。
func TestNoteLsJSON(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	// 空库：必须是 []，不是 null（Go 的 nil slice 会 marshal 成 null）
	out, err := runCLI(t, "note", "ls", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("note ls --json（空库）: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("空库应输出 []，实际 %q", out)
	}

	for _, args := range [][]string{
		{"--kind", "decision", "--project", "mnemo", "--", "沙箱里跑 pnpm build 必失败"},
		{"--kind", "gotcha", "--project", "pi", "--", "换平台要显式写 thinkingFormat"},
		{"--kind", "fact", "--project", "*", "--pinned", "--", "全局结论：库必须带 --db"},
	} {
		full := append([]string{"note", "add", "--db", dbPath}, args...)
		if o, err := runCLI(t, full...); err != nil {
			t.Fatalf("note add %v: %v\n%s", args, err, o)
		}
	}

	out, err = runCLI(t, "note", "ls", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("note ls --json: %v\n%s", err, out)
	}
	var notes []store.Note
	if err := json.Unmarshal([]byte(out), &notes); err != nil {
		t.Fatalf("--json 不是合法 JSON 数组: %v\n%s", err, out)
	}
	if len(notes) != 3 {
		t.Fatalf("应有 3 条，实际 %d:\n%s", len(notes), out)
	}

	// 字段名逐个比对（不靠 struct tag 自证）：GUI 模板直接吃这些键
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("原始 JSON 解析失败: %v", err)
	}
	have := map[string]bool{}
	for _, m := range raw {
		for k := range m {
			have[k] = true
		}
	}
	for _, k := range []string{"id", "project", "scope", "kind", "state", "text", "pinned", "created_at", "updated_at"} {
		if !have[k] {
			t.Fatalf("JSON 缺字段 %q（GUI 依赖它）: %s", k, out)
		}
	}

	// 过滤条件在 JSON 出口同样生效
	out, err = runCLI(t, "note", "ls", "--db", dbPath, "--json", "--project", "pi")
	if err != nil {
		t.Fatalf("note ls --json --project: %v", err)
	}
	notes = nil
	if err := json.Unmarshal([]byte(out), &notes); err != nil {
		t.Fatalf("过滤后 JSON 解析失败: %v\n%s", err, out)
	}
	if len(notes) != 1 || notes[0].Project != "pi" {
		t.Fatalf("--project pi 应只剩 1 条，实际 %d:\n%s", len(notes), out)
	}

	// 与文本出口条数一致（两个出口不能各算一套）
	txt, err := runCLI(t, "note", "ls", "--db", dbPath)
	if err != nil {
		t.Fatalf("note ls: %v", err)
	}
	lines := 0
	for _, l := range strings.Split(strings.TrimSpace(txt), "\n") {
		if strings.HasPrefix(l, "#") {
			lines++
		}
	}
	if lines != len(raw) {
		t.Fatalf("文本 %d 行 ≠ JSON %d 条:\n%s", lines, len(raw), txt)
	}
}

// noteIDsByText 从 `note ls --state X` 的输出里挑出正文含 needle 的笔记 id（测试用）。
func noteIDsByText(t *testing.T, dbPath, state, needle string) []string {
	t.Helper()
	out, err := runCLI(t, "note", "ls", "--db", dbPath, "--state", state)
	if err != nil {
		t.Fatalf("note ls: %v\n%s", err, out)
	}
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, needle) || !strings.HasPrefix(line, "#") {
			continue
		}
		id := strings.TrimPrefix(strings.Fields(line)[0], "#")
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
