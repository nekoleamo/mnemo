package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// legacyDB 造一个"写路径还没接 Normalize"时代的库：project 里是裸路径。
//
// 为什么用裸 SQL 而不是调 Upsert*：这些写入函数**已经**在归一化了（B0 的另一半），
// 用它们造数据就测不到回填 —— 回填要修的是历史上已经存进去的脏值。
func legacyDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	home, _ := os.UserHomeDir()
	// 「相对形态家目录」（无前导斜杠）必须用**当前机器的 home** 推导，
	// 不能写死某个用户名：CI 的 runner 跑上去用户名不是同一个，测试会红
	// （2026-11-30 发版时踩到：本地过、macos-latest 挂，顺带也是隐私问题）。
	homeRel := strings.TrimPrefix(home, string(filepath.Separator))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.W().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// 会话：一个在家目录跑（$HOME 那批的来源），一个在真实项目里跑
	// 先建 source：sessions.source_id 有外键（测试库开着 foreign_keys）
	exec(`INSERT INTO sources(id, kind, root, enabled) VALUES('pi','jsonl','/tmp/x',1)`)
	exec(`INSERT INTO sessions(id, source_id, harness, project, cwd, started_at, ended_at, turn_count, title)
		VALUES('s-home','pi','pi',?1,?1,1,2,1,''), ('s-proj','pi','pi','/w/fooproj','/w/fooproj',1,2,1,'')`, home)
	// facts：①家目录 + 有 cwd 的项目会话（能靠 cwd 找回）②相对形态家目录 ③普通路径
	exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids, built_at, model)
		VALUES(?1,'a','a','c','active','s-proj','',1,''), (?2,'b','b','c','active','','',1,''),
		       ('/Users/x/Documents/Working/mnemo','c','c','c','active','','',1,'')`, home, homeRel)
	// notes：普通路径
	exec(`INSERT INTO notes(project, scope, kind, state, text, created_at, updated_at)
		VALUES('/Users/x/Documents/Working/mnemo','local','decision','accepted','笔记',1,1)`)
	// cards：相对形态家目录
	exec(`INSERT INTO cards(session_id, project, title, digest, text, text_bigram, ts, built_at)
		VALUES('s-proj',?1,'t','d','x','',1,1)`, homeRel)
	return db
}

// TestProjectBackfillFromCwd 回填四条：家目录→cwd 找项目、相对形态→*、长路径→最后一段、sessions 同办。
//
// 这是方案 §3.2 的关键修正点：**$HOME 那批先按 session.cwd 回填再归一** ——
// 直接归一会把它们的归属一次性抹平（本机 499 条事实就是这种情况）。
func TestProjectBackfillFromCwd(t *testing.T) {
	db := legacyDB(t)
	home, _ := os.UserHomeDir()

	total, sample, err := db.NonNormalizedProjects(5)
	if err != nil {
		t.Fatal(err)
	}
	if total == 0 {
		t.Fatal("脏库里应该能数出待回填的行（doctor 靠它报数）")
	}
	if len(sample) == 0 {
		t.Fatal("样本不该是空的")
	}

	// dry-run 不改库
	rep, err := db.NormalizeProjects(true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != total {
		t.Fatalf("--dry 的条数 %d 与 doctor 的数 %d 不一致（两处判断出现了分歧）", rep.Total, total)
	}
	var stillHome int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM facts WHERE project = ?1`, home).Scan(&stillHome); err != nil {
		t.Fatal(err)
	}
	if stillHome != 1 {
		t.Fatalf("--dry 不该改库，facts 里家目录行应还是 1 行，得到 %d", stillHome)
	}

	// 真回填
	rep, err = db.NormalizeProjects(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Applied != rep.Total || rep.Applied == 0 {
		t.Fatalf("applied=%d total=%d，应相等且非 0", rep.Applied, rep.Total)
	}

	assertProj := func(table string, id int, want string) {
		t.Helper()
		var got string
		if err := db.R().QueryRow(`SELECT project FROM `+table+` WHERE id = ?1`, id).Scan(&got); err != nil {
			t.Fatalf("%s#%d: %v", table, id, err)
		}
		if got != want {
			t.Fatalf("%s#%d 的 project = %q，期望 %q", table, id, got, want)
		}
	}
	// ①$HOME 那条：靠会话 cwd（/w/fooproj）找回项目
	assertProj("facts", 1, "fooproj")
	// ②相对形态家目录 → *
	assertProj("facts", 2, "*")
	// ③普通长路径 → 最后一段
	assertProj("facts", 3, "mnemo")
	assertProj("notes", 1, "mnemo")
	// ④cards 同 ②
	assertProj("cards", 1, "*")
	// sessions：从 cwd 归一
	var sHome, sProj string
	if err := db.R().QueryRow(`SELECT project FROM sessions WHERE id='s-home'`).Scan(&sHome); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT project FROM sessions WHERE id='s-proj'`).Scan(&sProj); err != nil {
		t.Fatal(err)
	}
	if sHome != "*" {
		t.Fatalf("家目录会话的 project 应是 *，得到 %q", sHome)
	}
	if sProj != "fooproj" {
		t.Fatalf("项目会话的 project 应是 fooproj，得到 %q", sProj)
	}

	// 回填完 doctor 的数必须是 0（B0 的 gate 就是这个 0）
	if total, _, err := db.NonNormalizedProjects(5); err != nil || total != 0 {
		t.Fatalf("回填后仍有 %d 条不规范（期望 0）：%v", total, err)
	}
	// 原值留档：--revert 才有依据
	var raw string
	if err := db.R().QueryRow(`SELECT COALESCE(project_raw,'') FROM facts WHERE id = 1`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw != home {
		t.Fatalf("facts#1 的 project_raw = %q，期望原值 %q", raw, home)
	}
	// 幂等：再跑一次不改任何东西
	rep2, err := db.NormalizeProjects(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Total != 0 {
		t.Fatalf("第二次回填应为 0 条（幂等），得到 %d", rep2.Total)
	}
}

// TestProjectBackfillRevert 回填必须可撤销：--revert 靠 project_raw 读回原值。
//
// 为什么值得一条用例：回填是会动 1600+ 行数据的作业。没有可靠的回滚手段，
// 一次"顺手归一"就会变成不可逆的数据改写 —— 那是本项目最不愿付的代价。
func TestProjectBackfillRevert(t *testing.T) {
	db := legacyDB(t)
	home, _ := os.UserHomeDir()
	homeRel := strings.TrimPrefix(home, string(filepath.Separator))
	if _, err := db.NormalizeProjects(false); err != nil {
		t.Fatal(err)
	}
	n, err := db.RevertProjects(false)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("应该撤回了若干行")
	}
	// facts#2 原本是相对形态家目录
	var got string
	if err := db.R().QueryRow(`SELECT project FROM facts WHERE id = 2`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != homeRel {
		t.Fatalf("revert 后 facts#2 应回到 %q，得到 %q", homeRel, got)
	}
	// facts#1 原本是家目录
	if err := db.R().QueryRow(`SELECT project FROM facts WHERE id = 1`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != home {
		t.Fatalf("revert 后 facts#1 应回到 %q，得到 %q", home, got)
	}
	// 回填状态也清干净了（project_raw 置空）
	var left int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM facts WHERE project_raw IS NOT NULL`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("revert 之后 project_raw 应全空，还剩 %d 行", left)
	}
}

// TestWritePathsNormalizeProject 写路径统一过 Normalize（B0 的另一半）。
//
// 不修这里的话，回填完当天就又被写回脏值 —— "修完就复发"是最难查的那一类。
func TestWritePathsNormalizeProject(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	id, err := db.AddNote(Note{Project: "/Users/x/Documents/Working/mnemo", Kind: "decision", Text: "写路径要归一"})
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.R().QueryRow(`SELECT project FROM notes WHERE id = ?1`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "mnemo" {
		t.Fatalf("notes 写路径没归一：%q", got)
	}

	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root, enabled) VALUES('pi','jsonl','/tmp/x',1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", Project: "x", Cwd: "/x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertCard(Card{SessionID: "s1", Project: "/Users/x/Documents/Working/foo-proj", Title: "t", Text: "x", TS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT project FROM cards WHERE session_id = 's1'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "foo-proj" {
		t.Fatalf("cards 写路径没归一：%q", got)
	}

	if _, _, _, err := db.UpsertFacts([]Fact{{Project: "/Users/x/Documents/Working/mnemo", Subject: "构建", Claim: "走 sandbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT project FROM facts LIMIT 1`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "mnemo" {
		t.Fatalf("facts 写路径没归一：%q", got)
	}

	if err := db.UpsertSession(SessionRow{ID: "s2", SourceID: "pi", Harness: "pi", Project: "/Users/x/Documents/Working/mnemo", Cwd: "/Users/x/Documents/Working/mnemo"}); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT project FROM sessions WHERE id = 's2'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "mnemo" {
		t.Fatalf("sessions 写路径没归一：%q", got)
	}
}

// scope='repo' 的笔记**故意**存仓库根绝对路径（见 AddNote 注释）：不该被当成"还没归一"。
//
// 2026-11-30 全量测试抓到的误报：doctor 一直催 6 条 repo note 去 normalize-projects，
// 而它们归一会让两个同名仓库的记忆混成一份。
func TestRepoScopeNotesNotBackfilled(t *testing.T) {
	db := declTestDB(t)
	if _, err := db.AddNote(Note{Project: "/Users/x/Documents/Working/mnemo", Scope: "repo",
		Kind: "convention", Text: "仓库记忆存的是仓库根路径"}); err != nil {
		t.Fatal(err)
	}
	total, sample, err := db.NonNormalizedProjects(10)
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 || len(sample) != 0 {
		t.Fatalf("repo scope 的笔记不该进回填清单：total=%d sample=%+v", total, sample)
	}
	// 但 scope=local 的同类行仍然要报（别把整个 notes 表都放过）。
	// 必须用裸 SQL：AddNote 对 scope≠repo 会先归一化，造不出"脏数据"。
	if _, err := db.W().Exec(`INSERT INTO notes(project, scope, kind, state, text, created_at, updated_at)
		VALUES('/Users/x/Documents/Working/mnemo','local','decision','accepted','裸路径的脏数据',1,1)`); err != nil {
		t.Fatal(err)
	}
	total, _, err = db.NonNormalizedProjects(10)
	if err != nil {
		t.Fatal(err)
	}
	if total == 0 {
		t.Fatal("scope=local 的绝对路径仍应被报出来")
	}
}
