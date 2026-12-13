package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/adapters/sources"
	"github.com/nekoleamo/mnemo/internal/store"
)

// srcCheckCmd 采集覆盖自查（R3，2026-12-01）。
//
// 为什么需要：`src ls` 只列出**已登记**的源，于是"看起来在采、其实一条数据都没有"和
// "这个 harness 根本没接"长得一模一样。实测本机：pi 522 会话（在用）、claude **2** 会话
// （目录里有 8 个 jsonl，基本没入库）、codex **0**（`~/.codex/sessions` 不存在）。
// 这份自查把"每个已知 harness 到底有没有数据进来"一次说清，并给出下一步命令。
func srcCheckCmd(dbPath *string) *cobra.Command {
	c := &cobra.Command{
		Use:   "check",
		Short: "采集覆盖自查：每个已知 harness 的目录/登记/会话数，缺哪一步就给命令",
		Long: `对 adapters/sources 里的每个 spec（pi / claude / codex）检查四件事：

  ① 默认根目录在不在      ② 里面有多少可采集文件
  ③ 有没有登记成采集源    ④ 库里已经有多少会话

结论只有四种：在用 / 有文件没入库 / 空目录 / 没有这个目录。
"没有这个目录"不是错误 —— 是你不用那个 harness（那就别为它配任何东西）。

  mnemo src check
  mnemo src check --json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.OpenRead(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			health, err := db.SourceHealthAll()
			if err != nil {
				return err
			}
			byID := map[string]store.SourceHealth{}
			for _, h := range health {
				byID[h.ID] = h
			}
			out := cmd.OutOrStdout()
			specs := sources.All()
			sort.Slice(specs, func(i, j int) bool { return specs[i].ID < specs[j].ID })
			fmt.Fprintf(out, "%-9s %-26s %-8s %-8s %-7s %s\n", "harness", "默认根", "文件", "已登记", "库内会话", "结论")
			for _, sp := range specs {
				root := sp.RootDir()
				c := countCollectable(root, sp.Suffix)
				h, registered := byID[sp.ID]
				state, next := checkVerdict(root, c, registered, h.Sessions)
				fmt.Fprintf(out, "%-9s %-26s %-8d %-8s %-7d %s\n",
					sp.ID, oneLine(shortHome(root), 26), c.main, yesNo(registered), h.Sessions, state)
				if next != "" {
					fmt.Fprintf(out, "          → %s\n", next)
				}
				if c.side > 0 {
					fmt.Fprintf(out, "          （另有 %d 个子代理转录 agent-*.jsonl，内容只有 scaffold，不计入）\n", c.side)
				}
				if len(sp.Exclude) > 0 {
					// 打印实际生效的名单：yaml 里写错（尾斜杠/带路径）以前会静默失效
					fmt.Fprintf(out, "          exclude：%s（整枝跳过）\n", strings.Join(sp.Exclude, " · "))
				}
			}
			fmt.Fprintln(out, "\n（文件 = 默认根下的 *"+suffixOrAny(specs)+" 个数，最多数 500 个就停；结论为“没有这个目录”= 你不用那个 harness，忽略即可）")
			return nil
		},
	}
	return c
}

// checkVerdict 一行结论 + 下一步命令。
func checkVerdict(root string, fc fileCount, registered bool, sessions int64) (state, next string) {
	files := fc.main
	if _, err := os.Stat(root); err != nil {
		return "没有这个目录", ""
	}
	if files == 0 {
		if registered {
			// 登记了但一条可采集内容都没有：多半是这个 harness 根本没用过。
			// 别建议"换根路径" —— 那会让后来的人以为自己配错了。
			return "空目录（已登记，可 src disable）", ""
		}
		return "空目录", ""
	}
	if sessions > 0 {
		// 一个可采集文件基本对应一个会话：**会话数明显少于文件数**说明只入库了一部分
		// （本机实测：claude 目录 8 个 jsonl、库里只有 2 个会话 —— `src ls` 会把它显示成
		// “启用 / 2 会话”，看上去一切正常，实际 3/4 的记忆根本没进来）。
		if files < 500 && sessions < int64(files) {
			return fmt.Sprintf("部分入库（会话 %d / 文件 %d）", sessions, files), "mnemo index --source <id>"
		}
		return "在用", ""
	}
	if registered {
		return "有文件没入库", "跑一次索引：mnemo index --source <id>"
	}
	return "有文件但没登记", "mnemo init（自动登记探测到的源）或 mnemo index --source <id> --root " + root
}

// fileCount 一次遍历的结果。
//
// 为什么要分主会话与子代理：Claude Code 把 spawned agent 的转录写成 `agent-<id>.jsonl`
// （首行 `isSidechain: true`），内容通常只有一条 "Warmup" —— 把它们算进"可采集文件"会
// 让自查给出"部分入库"这种误导结论（本机实测：8 个文件里 6 个是这种、另外 2 个还是 **0 字节**）。
// 0 字节文件也不算：会话从空文件里抽不出任何事件，采它只会多一条空会话。
type fileCount struct {
	main int // 主会话文件（非 agent-*、非空）
	side int // 子代理转录
}

func countCollectable(root, suffix string) fileCount {
	if suffix == "" {
		suffix = ".jsonl"
	}
	var c fileCount
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 单个目录读不了不该让整份自查失败
		}
		if d.IsDir() || !strings.HasSuffix(strings.ToLower(p), suffix) {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil && info.Size() == 0 {
			return nil
		}
		if strings.HasPrefix(filepath.Base(p), "agent-") {
			c.side++
			return nil
		}
		c.main++
		if c.main >= 500 {
			return fs.SkipAll
		}
		return nil
	})
	return c
}

func yesNo(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

func suffixOrAny(specs []sources.Spec) string {
	for _, s := range specs {
		if s.Suffix != "" {
			return s.Suffix
		}
	}
	return ".jsonl"
}

// shortHome 把 home 目录换成 ~（自查表格里全是长路径会挤成一团）。
func shortHome(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

// ---- 排除表体检（a4，2026-12-10）----
//
// 两条都**只报不写**：doctor 不该替人改评测口径（排除表是口径的唯一记录，
// 误改一次整套成绩就不可归因）。修法都写在提醒里，动手由人或 `bench verify` 完成。
//
// 为什么落在这个文件、由 checkBaselineDoc 调用：doctor 已经在那边拿着 store.DB，
// 而这两条与"基线文档与库是否自洽"同属评测口径自检（同一节输出，读一条就够）。

const (
	// contamWindowMaxSessions 窗口内最多判多少个会话（超过只判最近这么多并注明已截断）。
	contamWindowMaxSessions = 200
	// contamWindowMaxBytes 窗口内 events.text 的字节上限；超过就从最旧的一端丢会话。
	contamWindowMaxBytes = 5 << 20
	// contamMinHits 命中几条不同题面才算"疑似出题/分析会话"（与 bench contaminate 同一判据）。
	contamMinHits = 2
)

// benchExcludeDoctorChecks doctor 的两个排除表体检（只报不写）。
func benchExcludeDoctorChecks(warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	if db == nil {
		return
	}
	dir, tried := resolveEvalSetsDir("", defaultDB())
	excludeContaminationCheck(warn, ok, db, dir, tried)
	excludeZombieCheck(warn, ok, db, dir)
}

// excludeContaminationCheck a4-1「含题面但未排除」。
//
// 判据接现成的 `bench contaminate`（≥2 条不同题面；跳过已在排除表的会话），但**不**走
// 「每会话 × 每题一次 instr」那条路 —— 实测窗口上 0.97 ms/条会把 2.4 s 的体检拖成 3.7 s（+51%）。
// 这里改成「一次取窗口 events.text，Go 侧内存匹配」（0.53 MB × 1205 条题面 ≈ 几十 ms）。
// 时间窗 = 最近一次**搬进活库的地板行**（bench_results.created_at 最大值）：那是"上一次重钉
// 到现在"之间新增的会话，也就是最可能含本轮题面的那批。库里没有地板行 → 显式报「无参照」
// （CI / 新库必然如此），不许静默绿。
//
// 为什么不能只看 mnemo_version <> ”：每次 --save 都写非空版本（benchProvenance 兜底 "unknown"），
// 于是例行 `bench sweep --save` / `bench doc --save` 会把窗口推到 now，这条体检就在"0 个新会话"
// 上判绿，实际一个会话都没扫（2026-12-12 审查）。现在只认 promote 搬入的行：那些行的
// db_snapshot 指向**快照**，而活库上的 --save 写的是活库自己。
func excludeContaminationCheck(warn, ok func(string, ...any), db *store.DB, dir string, tried []string) {
	if dir == "" {
		// 不是 git checkout / 不在仓库里跑 doctor 是常态：这不是健康问题，但要显式说明跳过了什么。
		ok("排除表体检：没找到评测集清单 eval-sets.txt（试过：%s）→ 本轮不核对新会话是否含题面", strings.Join(tried, "、"))
		return
	}
	var since int64
	// 写入侧存的是 filepath.Abs(dbPath)（benchProvenance），而 db.Path() 原样返回打开时的路径：
	// `--db ./mnemo.db` 时两边字面不等，窗口又会被推到当下、体检空转（2026-12-12 审查）。
	// SQLite 没有 path 归一函数，所以按快照路径分组取回，在 Go 侧比较。
	rows, qerr := db.R().Query(`SELECT db_snapshot, MAX(created_at) FROM bench_results
		WHERE COALESCE(mnemo_version,'') <> '' AND COALESCE(db_snapshot,'') <> ''
		GROUP BY db_snapshot`)
	if qerr != nil {
		warn("排除表体检：读不到最近一次搬进活库的评测地板（%v）→ 跳过「新会话含题面」判断", qerr)
		return
	}
	livePath := cleanAbs(db.Path())
	for rows.Next() {
		var snap string
		var at int64
		if serr := rows.Scan(&snap, &at); serr != nil {
			rows.Close()
			warn("排除表体检：读地板行失败（%v）→ 跳过「新会话含题面」判断", serr)
			return
		}
		// 身份比较而不是字面串：软链 / 大小写差异会让同一个库比不相等，于是例行 --save 的
		// 快照行又被当成地板来源（2026-12-12 审查）。快照已被删时 sameFile 返回 false，
		// 正好保留「快照行仍是地板」的语义。
		if cleanAbs(snap) == livePath || sameFile(snap, db.Path()) {
			continue // 活库上的例行 --save 不是地板来源
		}
		if at > since {
			since = at
		}
	}
	// 迭代错误 ≠「没有地板行」：前者是读坏了，后者是确实无参照（2026-12-12 审查）。
	if rerr := rows.Err(); rerr != nil {
		rows.Close()
		warn("排除表体检：扫地板行失败（%v）→ 跳过「新会话含题面」判断", rerr)
		return
	}
	rows.Close()
	if since == 0 {
		// 显式「无参照」而不是静默绿：新库 / CI 必然走到这里，但读者要知道这条没判。
		ok("排除表体检：库里没有搬进活库的地板行（无参照）→ 跳过「新会话含题面」判断（先跑一次 bench auto 钉地板）")
		return
	}
	// 题面：在册集（eval-sets.txt）里 ≥8 字的，去重；label_issue / 无真值的不当判据（contaminate 同口径）
	sets, known := evalManifestSets(dir)
	if !known {
		ok("排除表体检：%s 里没有 eval-sets.txt → 本轮不核对在册题面", dir)
		return
	}
	seen := map[string]bool{}
	var qs []string
	for name := range sets {
		rows, err := readGolden(filepath.Join(dir, name+".jsonl"))
		if err != nil {
			continue
		}
		for _, g := range rows {
			q := strings.TrimSpace(g.Q)
			if g.Expect == "" || g.LabelIssue || len([]rune(q)) < 8 || seen[q] {
				continue
			}
			seen[q] = true
			qs = append(qs, q)
		}
	}
	if len(qs) < contamMinHits {
		ok("排除表体检：在册集里可判定的长题面只有 %d 条（< %d），跳过污染扫描", len(qs), contamMinHits)
		return
	}
	excl := evalExcludes(filepath.Join(dir, "exclude-sessions.txt"))

	type sess struct {
		id, title string
		at        int64
	}
	var list []sess
	truncated := false
	rows, err := db.R().Query(`SELECT id, COALESCE(title,''), started_at FROM sessions
		WHERE started_at > ?1 ORDER BY started_at DESC`, since)
	if err != nil {
		warn("排除表体检：查窗口会话失败（%v）→ 跳过", err)
		return
	}
	for rows.Next() {
		var s sess
		if err := rows.Scan(&s.id, &s.title, &s.at); err != nil {
			rows.Close()
			warn("排除表体检：读窗口会话失败（%v）→ 跳过", err)
			return
		}
		if len(list) >= contamWindowMaxSessions {
			truncated = true
			continue
		}
		if hitExcluded(s.id, excl) {
			continue
		}
		list = append(list, s)
	}
	rows.Close()
	if len(list) == 0 {
		ok("排除表体检：上次重钉之后新增的 %d 个会话里没有未排除的（题面 %d 条）", 0, len(qs))
		return
	}
	// 一次取窗口 events.text（分批：SQLite 变量上限 999）
	texts := make(map[string]string, len(list))
	totalBytes := 0
	for i := 0; i < len(list); i += 400 {
		j := i + 400
		if j > len(list) {
			j = len(list)
		}
		ph := make([]string, len(list[i:j]))
		args := make([]any, len(list[i:j]))
		for k, s := range list[i:j] {
			ph[k] = "?" + strconv.Itoa(k+1)
			args[k] = s.id
		}
		er, err := db.R().Query(`SELECT session_id, COALESCE(text,'') FROM events
			WHERE session_id IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			warn("排除表体检：读窗口正文失败（%v）→ 跳过", err)
			return
		}
		for er.Next() {
			var sid, tx string
			if err := er.Scan(&sid, &tx); err != nil {
				continue
			}
			texts[sid] += tx
			texts[sid] += "\n"
		}
		er.Close()
	}
	// 字节超限：从最旧的一端丢会话（list 是新→旧）
	keep := list
	for _, s := range keep {
		totalBytes += len(texts[s.id])
	}
	for len(keep) > 1 && totalBytes > contamWindowMaxBytes {
		totalBytes -= len(texts[keep[len(keep)-1].id])
		keep = keep[:len(keep)-1]
		truncated = true
	}
	var suspects []string
	for _, s := range keep {
		tx := texts[s.id]
		if tx == "" {
			continue
		}
		n := 0
		for _, q := range qs {
			if strings.Contains(tx, q) {
				n++
			}
		}
		if n >= contamMinHits {
			suspects = append(suspects, fmt.Sprintf("%s(含 %d 条)", shortSession(s.id), n))
		}
	}
	note := ""
	if truncated {
		note = fmt.Sprintf("；窗口 %d+ 个会话/正文超 %d MB 已截断到最近 %d 个", len(list), contamWindowMaxBytes>>20, len(keep))
	}
	if len(suspects) == 0 {
		ok("排除表体检：上次重钉后 %d 个新会话里没有含 ≥%d 条题面又未排除的%s", len(keep), contamMinHits, note)
		return
	}
	warn("%d 个会话含 ≥%d 条在册题面却不在排除表里：%s%s → 加进 bench/golden/exclude-sessions.txt（逐字抢答会隐形压低地板；`mnemo contaminate` 可复核）",
		len(suspects), contamMinHits, strings.Join(suspects, "、"), note)
}

// excludeZombieCheck a4-2「僵尸排除条目」：三态分开报 —— 活 / 软删 / 查无此会话。
//
// 只有「查无此会话」是归档候选（`bench verify --archive-excludes`）；软删行还在、
// 源文件可能被游标重写回，一律只报不搬。
func excludeZombieCheck(warn func(string, ...any), ok func(string, ...any), db *store.DB, dir string) {
	path := filepath.Join(dir, "exclude-sessions.txt")
	entries, err := readExcludeEntries(path)
	if err != nil {
		return // 线上/新克隆没有这张表是常态，不当缺陷
	}
	if len(entries) == 0 {
		return
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, strings.ToLower(e.ID))
	}
	live, soft, missing := classifyExcludes(db, ids)
	if len(live) == 0 && len(soft) == 0 {
		// 表里一条都匹配不到：这个库不是攒这张表的那个库（测试库 / 别人的库）。
		// 那不是"14 条僵尸"，而是"这张表与这个库无关" —— 报成问题只会制造假警报。
		ok("排除表体检：%d 条排除条目在当前库一条都匹配不到（表与这个库不是同一批语料）→ 跳过僵尸判断", len(ids))
		return
	}
	if len(soft) > 0 {
		warn("排除表里 %d 条只匹配到软删会话（行还在、源文件可能被游标重写回）：只报不搬 → %s",
			len(soft), shortIDList(soft, 6))
	}
	if len(missing) > 0 {
		warn("排除表里 %d 条按前缀在当前库查无此会话（僵尸条目）：%s → `mnemo bench verify --archive-excludes`（默认 dry-run）",
			len(missing), shortIDList(missing, 6))
		return
	}
	ok("排除表 %d 条：活 %d / 软删 %d / 查无此会话 0", len(ids), len(live), len(soft))
}

// shortIDList 前 n 个短 id，多余的用「等 N 条」收尾（体检不刷长表）。
func shortIDList(ids []string, n int) string {
	if len(ids) <= n {
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = shortSession(id)
		}
		return strings.Join(out, "、")
	}
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = shortSession(ids[i])
	}
	return strings.Join(out, "、") + fmt.Sprintf(" 等 %d 条", len(ids))
}

// cleanAbs 路径归一（比较"是不是同一份库"用）：能 Abs 就 Abs，再做 Clean。
func cleanAbs(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.Clean(p)
}
