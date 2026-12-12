package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestCountCollectable 采集自查的文件计数口径。
//
// 为什么要分三类（本机实测踩到的）：Claude Code 把 spawned agent 的转录写成
// `agent-<id>.jsonl`，内容常常只有一条 "Warmup"；而空闲会话的主转录可以是 **0 字节**。
// 把它们都算成"可采集文件"，自查就会给出"部分入库（会话 2 / 文件 8）"这种误导结论。
func TestCountCollectable(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("aaa.jsonl", `{"type":"session"}`+"\n")
	write("bbb.jsonl", "")
	write("agent-1.jsonl", `{"isSidechain":true}`+"\n")
	write("agent-2.jsonl", `{"isSidechain":true}`+"\n")
	write("note.md", "不是 jsonl")

	c := countCollectable(dir, ".jsonl")
	if c.main != 1 || c.side != 2 {
		t.Fatalf("应为主 1 / 子代理 2（空文件与 .md 不计），得到 main=%d side=%d", c.main, c.side)
	}
	if got := countCollectable(filepath.Join(dir, "没有这个目录"), ".jsonl"); got.main != 0 {
		t.Fatalf("不存在的目录应为 0，得到 %d", got.main)
	}
}

// TestCheckVerdict 结论口径：只有"目录有文件但库里没有"才算硬缺口。
func TestCheckVerdict(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name       string
		fc         fileCount
		registered bool
		sessions   int64
		want       string
		nextHas    string
	}{
		{"不存在", fileCount{}, false, 0, "没有这个目录", ""},
		{"空目录", fileCount{}, false, 0, "空目录", ""},
		{"登记了但是空", fileCount{}, true, 2, "空目录（已登记", ""},
		{"有文件没登记", fileCount{main: 3}, false, 0, "有文件但没登记", "mnemo init"},
		{"登记了没索引", fileCount{main: 3}, true, 0, "有文件没入库", "有文件没入库"},
		{"部分入库", fileCount{main: 8}, true, 2, "部分入库", "index"},
		{"在用", fileCount{main: 3}, true, 5, "在用", ""},
	}
	for _, c := range cases {
		root := dir
		if c.name == "不存在" {
			root = filepath.Join(dir, "没有这个目录")
		}
		state, next := checkVerdict(root, c.fc, c.registered, c.sessions)
		if !strings.Contains(state, c.want) {
			t.Fatalf("%s：结论应为 %q，得到 %q", c.name, c.want, state)
		}
		if c.nextHas != "" && !strings.Contains(next, c.nextHas) && !strings.Contains(state, c.nextHas) {
			t.Fatalf("%s：下一步应包含 %q，得到 %q / %q", c.name, c.nextHas, state, next)
		}
	}
	if got, _ := checkVerdict(filepath.Join(dir, "没有这个目录"), fileCount{}, false, 0); got != "没有这个目录" {
		t.Fatalf("目录不存在应报“没有这个目录”，得到 %q", got)
	}
}

// ---- a4 两条排除表体检（2026-12-10）----

// seedContam 造一个"窗口内两个新会话 + 一条带版本印记的地板行"的库与在册集目录。
func seedContam(t *testing.T, dbPath string) (setDir string, qs []string) {
	t.Helper()
	setDir = t.TempDir()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	qs = []string{
		"沙箱里跑构建脚本会不会被杀掉",
		"如何把 pi 的会话索引进 mnemo 库",
	}
	for i, q := range qs {
		if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title)
			VALUES (?, 'pi','pi','p', ?, '会话')`, fmt.Sprintf("01con%03d-aaaa-bbbb-cccc-dddddddddddd", i), 2000+i); err != nil {
			t.Fatal(err)
		}
		// 每个会话里都逐字含**两条**题面（一条只是顺带提及，不是判据）
		for j, qq := range qs {
			if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
				VALUES (?, ?, ?, 'user','msg', ?, ?, ?)`, fmt.Sprintf("01con%03d-aaaa-bbbb-cccc-dddddddddddd", i), j, 2000+i, qq, qq, fmt.Sprintf("h%d-%d", i, j)); err != nil {
				t.Fatal(err)
			}
		}
		_ = q
	}
	// 地板行：created_at 早于上面两个会话 → 窗口 = 这两个会话。
	// db_snapshot 必须指向**快照**（≠ 活库）：只有 promote 搬进来的行是这个形状。
	if _, err := db.W().Exec(`INSERT INTO bench_results(set_path, kind, n, hit1, hit3, hit8, mrr, fp, p50_ms, p95_ms, tier, sessions_at, created_at, mnemo_version, build_commit, db_snapshot)
		VALUES ('x.jsonl','合计',1,1,1,1,1,0,1,1,'base',1,1000,'v0.0.1','deadbeef','/tmp/mnemo-snap-seed.db')`); err != nil {
		t.Fatal(err)
	}
	// 在册集：两套，题面就是上面那两句（≥8 字）
	write := func(name string) {
		f, err := os.Create(filepath.Join(setDir, name+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, q := range qs {
			fmt.Fprintf(f, `{"q":%q,"kind":"path","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd"}`+"\n", q)
		}
	}
	write("a")
	write("b")
	if err := os.WriteFile(filepath.Join(setDir, "eval-sets.txt"), []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return setDir, qs
}

func TestExcludeContaminationCheck(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	setDir, _ := seedContam(t, dbPath)
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var warns, oks []string
	warn := func(f string, a ...any) { warns = append(warns, fmt.Sprintf(f, a...)) }
	ok := func(f string, a ...any) { oks = append(oks, fmt.Sprintf(f, a...)) }

	// 1) 两个会话逐字含 2 条题面 → 必须报出来，且**不打印题面原文**（§23 纪律）
	excludeContaminationCheck(warn, ok, db, setDir, nil)
	if len(warns) != 1 || !strings.Contains(warns[0], "含 ≥2 条在册题面") {
		t.Fatalf("应报出污染会话：warns=%v oks=%v", warns, oks)
	}
	for _, q := range []string{"沙箱里跑构建脚本", "如何把 pi 的会话索引进 mnemo"} {
		if strings.Contains(warns[0], q) {
			t.Fatalf("提醒里不得出现题面原文：%s", warns[0])
		}
	}

	// 2) 把它们加进排除表 → 不再报
	path := filepath.Join(setDir, "exclude-sessions.txt")
	if err := os.WriteFile(path, []byte("01con000\n01con001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	warns, oks = nil, nil
	excludeContaminationCheck(warn, ok, db, setDir, nil)
	if len(warns) != 0 {
		t.Fatalf("排除后不该再报：%v", warns)
	}
	os.Remove(path)

	// 2b) 例行 --save（活库上的行：db_snapshot = 活库自己）不得把窗口推到当下。
	// 以前窗口取全表 MAX(created_at)，于是 `bench sweep --save && mnemo doctor` 这条
	// 官方建议的命令自己让体检空转（2026-12-12 审查）。
	if w, werr := store.Open(dbPath); werr != nil {
		t.Fatal(werr)
	} else {
		if _, err := w.W().Exec(`INSERT INTO bench_results(set_path, kind, n, hit1, hit3, hit8, mrr, fp, p50_ms, p95_ms, tier, sessions_at, created_at, mnemo_version, build_commit, db_snapshot)
			VALUES ('x.jsonl','合计',1,1,1,1,1,0,1,1,'base',1,?1,'v0.0.2','deadbeef',?2)`, store.NowMS(), dbPath); err != nil {
			w.Close()
			t.Fatal(err)
		}
		w.Close()
	}
	warns, oks = nil, nil
	excludeContaminationCheck(warn, ok, db, setDir, nil)
	if len(warns) != 1 || !strings.Contains(warns[0], "含 ≥2 条在册题面") {
		t.Fatalf("活库上的 --save 不应动窗口（仍应报污染）：warns=%v oks=%v", warns, oks)
	}

	// 2c) 句柄用**相对路径**打开、行里的 db_snapshot 是绝对路径 —— 仍是同一个库，不得动窗口。
	// 以前直接拿 db.Path() 拼字面比较（写入侧存的是 Abs），`--db ./mnemo.db` 时
	// 比不上 → 窗口又推到当下 → 体检空转（2026-12-12 审查）。
	if cwd, cerr := os.Getwd(); cerr == nil {
		if rel, rerr := filepath.Rel(cwd, dbPath); rerr == nil {
			roRel, oerr := store.OpenRead(rel)
			if oerr != nil {
				t.Fatalf("相对路径打开：%v", oerr)
			}
			warns, oks = nil, nil
			excludeContaminationCheck(warn, ok, roRel, setDir, nil)
			roRel.Close()
			if len(warns) != 1 {
				t.Fatalf("相对路径打开的同一份库不该动窗口（db.Path()=%q）：warns=%v oks=%v", rel, warns, oks)
			}
		}
	}

	// 3) 库里没有带版本印记的地板行 → 显式报「无参照」，不是静默绿
	if w, werr := store.Open(dbPath); werr != nil {
		t.Fatal(werr)
	} else {
		if _, err := w.W().Exec(`UPDATE bench_results SET mnemo_version=''`); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	warns, oks = nil, nil
	excludeContaminationCheck(warn, ok, db, setDir, nil)
	if len(warns) != 0 || len(oks) != 1 || !strings.Contains(oks[0], "无参照") {
		t.Fatalf("无地板行时应显式报「无参照」（不是静默、也不该算健康问题）：warns=%v oks=%v", warns, oks)
	}
}

func TestExcludeZombieCheck(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "exclude-sessions.txt")
	body := "# --- 2026 ---\n01cli000  # 活会话\n01gone00  # 早就 forget 掉的\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var warns []string
	warn := func(f string, a ...any) { warns = append(warns, fmt.Sprintf(f, a...)) }
	ok := func(f string, a ...any) {}
	excludeZombieCheck(warn, ok, db, dir)
	if len(warns) != 1 || !strings.Contains(warns[0], "查无此会话") || !strings.Contains(warns[0], "01gone00") {
		t.Fatalf("应报出僵尸条目：%v", warns)
	}
	// 只报不写：表文件一字不改
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("体检不得改表：\n%s", got)
	}
}
