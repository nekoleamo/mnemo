package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// bench auto：后台自动评测的**唯一入口**（maintain 的定期评测、界面的「跑一次」）。
//
// 为什么必须要它（2026-12-08 审查）：这两处以前直接 spawn `bench eval/sweep --db <活库>`，
// 而 `guardLiveDB` 与 preflight 都会拒 —— 后台任务注定失败，spawnSelf 又把 stderr 丢了，
// 表现就是"疑似失败"且无法复现。评测纪律①（只在快照上量）不该靠每个调用方各自记：
// 这里把「冻结快照 → 在快照上跑 → 成绩搬回活库」封成一条命令，调用方只管 spawn 它。
func benchAutoCmd() *cobra.Command {
	var dbPath, filesCSV, setPath string
	var quiet bool
	var exclFile, excludeSince string
	var promoteLive bool
	var tiersCSV, allDir string
	var allSets, dry bool
	c := &cobra.Command{
		Use:   "auto --db <活库> (--files a,b | --set <集>)",
		Short: "后台自动评测：冻结快照 → 在快照上跑 → 成绩搬回活库",
		Long: `后台自动评测的入口（maintain / 界面用）：先冻结一份快照，再在快照上逐集评测，
最后把带版本印记的成绩搬回活库。

为什么不能在活库上直接跑：活库上有后台维护在重建页/卡、当前会话还在涨，
同一套集过一周就不再是同一批数（docs/实测与基线.md §0 纪律①）。

  mnemo bench auto --db ./mnemo.db --files a.jsonl,b.jsonl          # 跟当前档位（MNEMO_TIER / 库 meta）
  mnemo bench auto --db ./mnemo.db --all --tiers base,pro           # 在册集全跑（读 bench/golden/eval-sets.txt）

--all：按 <dir>/eval-sets.txt 的**在册集**跑（已停用的集不会混进来）。不给 --dir 时依次试
   cwd/bench/golden、cwd 的上级目录、库同目录 —— 脱离进程（maintain/cron/UI）的 cwd 不保证是仓库根。
   钉地板一律用它 —— 手抄 --files 漏一套，文档表就会少一行且命令照样成功。

--tiers：**钉地板必须两档一起**（base / pro 的分数线不同，只跑一档会让文档表少掉半列，
--write-doc 会拒写）。给 --tiers 时两档跑在同一份刚冻结的快照上，最后统一搬回活库。
--dry：只打印"会跑什么"（解析出的集清单、档位、快照目录与命名），不冻结、不评测、不落库。
   误触发一次全量评测代价是几分钟 + 一份 1 GB 快照，动手前先看一遍这条路。
--quiet：只保留每集合计行 + ⚠/跳过/口径类警告（后台日志要能回答"这组数可不可信"），
其余明细丢掉；不加 --quiet 原样输出子命令的逐集结果。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var files []string
			setsDir := "" // --all 解析到的清单目录（真跑也要打出来，否则事后无法归因用了哪份清单）
			if allSets {
				abs, tried := resolveEvalSetsDir(strings.TrimSpace(allDir), dbPath)
				if abs == "" {
					return fmt.Errorf("找不到评测集清单 eval-sets.txt（试过：%s）：用 `--dir <评测集目录>` 指一下，或用 --files 逐个给", strings.Join(tried, "、"))
				}
				manifest, _ := evalManifestSets(abs)
				names := make([]string, 0, len(manifest))
				for n := range manifest {
					names = append(names, n)
				}
				sort.Strings(names)
				for _, n := range names {
					files = append(files, filepath.Join(abs, n+".jsonl"))
				}
				setsDir = abs
			}
			if setPath != "" {
				files = append(files, setPath)
			}
			for _, f := range strings.Split(filesCSV, ",") {
				if f = strings.TrimSpace(f); f != "" {
					files = append(files, f)
				}
			}
			if len(files) == 0 {
				return fmt.Errorf("要 --files a,b 或 --set <集>")
			}
			tiers, err := parseBenchTiers(tiersCSV)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()

			// 排除表路径**绝对化**（a1，2026-12-10）：子 eval 的默认值是相对路径，
			// 而本命令的 cwd 不保证是仓库根（maintain/cron/UI 全是 spawn）。
			// 优先用 --all 解析到的清单目录（与 eval-sets.txt 同处），否则用第一套集所在目录。
			exclPath := exclFile
			if exclPath == "" {
				if setsDir != "" {
					exclPath = filepath.Join(setsDir, "exclude-sessions.txt")
				} else if d, derr := filepath.Abs(filepath.Dir(files[0])); derr == nil {
					exclPath = filepath.Join(d, "exclude-sessions.txt")
				}
			}
			// 读不到就不再静默失效：只打 ⚠（退出码仍 0，否则后台评测会从“能跑”变“失败”），
			// 并把“不可归因”写进输出 —— ⚠ 行在 autoBenchReport 的 quiet 白名单里，不会丢。
			if _, xerr := loadExcludes(exclPath); xerr != nil {
				warnExcludeMissing(out, exclPath, xerr)
			}

			// 1) 冻结快照（放到 weekly-snap：与周任务同一处目录、**互斥的文件名前缀**）。
			// 必须**不以 `mnemo-` 开头**：周任务的清理是 `find -name 'mnemo-*.db' -mtime +7`，
			// 只要我们的名字落在那个 glob 里，被成绩行引用的快照过 7 天照样会被它删掉
			// （2026-12-08 审查：`mnemo-auto-` 仍然匹配该 glob，等于没分开）。
			dir := filepath.Join(dataRoot(), "weekly-snap")
			snap := filepath.Join(dir, fmt.Sprintf("bench-auto-%s-%d.db", time.Now().Format("20060102-150405"), os.Getpid()))
			if dry {
				fmt.Fprintf(out, "dry：不冻结、不评测、不落库\n")
				fmt.Fprintf(out, "  活库：%s\n", dbPath)
				fmt.Fprintf(out, "  快照：%s/bench-auto-<日期>-<时间>-<pid>.db（会新冻结一份，带 .snapshot 名片）\n", dir)
				fmt.Fprintf(out, "  档位：%s\n", tierLabelAll(tiers))
				fmt.Fprintf(out, "  排除表：%s（读不到就是本轮不含排除、不可归因）\n", exclPath)
				fmt.Fprintf(out, "  集（%d 套）：\n", len(files))
				for _, f := range files {
					mark := ""
					if _, err := os.Stat(f); err != nil {
						mark = "  ⚠ 文件不存在（真跑时这一集会失败）"
					} else if kind, kerr := benchSetKind(f); kerr != nil {
						mark = "  ⚠ " + kerr.Error() + "（真跑时这一集会失败）"
					} else if kind == benchSetDoc {
						// doc 集走 bench doc（真值是文件）；不标出来就无法解释为什么一套集 2 秒就跑完
						mark = "  [doc 集：真值=文件，走 bench doc]"
					}
					fmt.Fprintf(out, "    - %s%s\n", f, mark)
				}
				fmt.Fprintf(out, "  完事后：`bench baseline --promote <那份快照>` 搬回活库（本命令自动做）\n")
				return nil
			}
			ver, berr := backupSnapshot(dbPath, snap)
			if berr != nil {
				return fmt.Errorf("冻结快照失败：%w", berr)
			}
			fmt.Fprintf(out, "已冻结快照 %s（schema v%d），在它上面跑 %d 套%s\n",
				filepath.Base(snap), ver, len(files), tierSuffix(tiers))
			// 兜底命中（从 cwd 逐级向上 / 库同目录找到的那份）只有打出来才可归因：
			// 否则误捡到另一份 eval-sets.txt 时，日志只写「跑 N 套」，没人能看出是哪份清单。
			if setsDir != "" {
				fmt.Fprintf(out, "清单：%s\n", filepath.Join(setsDir, "eval-sets.txt"))
			}

			// 2) 快照上跑：走用户同一条 `bench sweep`（子 eval 各自 preflight + 落库 + 逐集趋势）。
			// 始终让 sweep 打全（含每集 | 合计 | 行），由我们按 quiet 过滤：
			// 传 --quiet 给它会把每集成绩一起吞掉，日志就失去证据价值（2026-12-08 审查）。
			// 档位：给了 --tiers 就**在同一份快照上**逐档跑（跨档比的前提是同一批数）；
			// 不给则沿当前口径（MNEMO_TIER / 库 meta）—— maintain / UI 走的是这条。
			prevTier, hadTier := os.LookupEnv("MNEMO_TIER")
			defer func() {
				if hadTier {
					_ = os.Setenv("MNEMO_TIER", prevTier)
				} else {
					_ = os.Unsetenv("MNEMO_TIER")
				}
			}()
			for _, t := range tiers {
				if t != "" {
					_ = os.Setenv("MNEMO_TIER", t)
				}
				args := []string{"bench", "sweep", "--db", snap, "--files", strings.Join(files, ","), "--save"}
				if exclPath != "" {
					args = append(args, "--exclude-file", exclPath)
				}
				if excludeSince != "" {
					args = append(args, "--exclude-since", excludeSince)
				}
				var buf strings.Builder
				sub := rootCmd()
				sub.SetOut(&buf)
				sub.SetErr(&buf)
				sub.SetArgs(args)
				err = sub.ExecuteContext(cmd.Context())
				// 子命令输出无论成败都要落地：spawn 出去的后台任务，stdout/stderr 是唯一证据
				// （2026-12-08 审查：以前成功路径直接丢掉，日志里连每集 | 合计 | 那行都没有）。
				fmt.Fprint(out, autoBenchReport(buf.String(), quiet))
				if err != nil {
					return fmt.Errorf("快照上评测失败（%s，快照留着：%s）：%w", tierLabel(t), snap, err)
				}
			}

			// 3) 搬回活库：promote 保留原 created_at 与原始 provenance（不在活库上重写历史）
			//    实验口径（--exclude-since）的成绩落库时记成 mode=since-<日期-时分>（bench eval --save
			//    拒绝无 mode 的冻结口径），同组删除按 set+tier+mode，所以搬回去**不会顶掉地板行**；
			//    真实后果是活库里多出一组实验行 —— 体检/文档表只认默认 mode（已按此对齐，
			//    2026-12-12 审查），但默认仍不搬：没人会在“当前成绩”里找它。
			if excludeSince != "" && !promoteLive {
				fmt.Fprintf(out, "⚠ 冻结口径（--exclude-since %s）是对照实验：成绩留在快照里，不搬回活库（搬回去会在活库多出一组 mode=since-… 的实验行）\n", excludeSince)
				// 不搬回就没有 bench_results 引用，下一轮普通 bench auto 会把这份快照当第 3 份清掉。
				// 所以这条分支不动清理，并把宿命写出来。
				fmt.Fprintf(out, "  快照：%s（要留数就先 --promote 或自己备份：没进活库的快照会在后续评测里被清掉）\n", snap)
				return nil
			}
			live, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer live.Close()
			n, err := promoteBaseline(live, snap)
			if err != nil {
				return fmt.Errorf("把成绩搬回活库失败（快照留着：%s）：%w", snap, err)
			}
			fmt.Fprintf(out, "已把 %d 行成绩搬回 %s\n", n, filepath.Base(dbPath))
			pruneBenchSnapshots(dir, 2, snap, dbPath)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "活库路径（快照从它冻结）")
	f.StringVar(&filesCSV, "files", "", "逗号分隔的评测集（maintain 传过期的那几套）")
	f.StringVar(&setPath, "set", "", "单套评测集（界面「跑一次」用）")
	f.BoolVar(&allSets, "all", false, "跑 <dir>/eval-sets.txt 里的全部在册集（钉地板用它，别手抄 --files）")
	f.StringVar(&allDir, "dir", "", "--all 使用的评测集目录（含 eval-sets.txt；默认从 cwd/上级/库同目录里找）")
	f.StringVar(&tiersCSV, "tiers", "", "逗号分隔的档位（base,pro）：钉地板必须两档一起；不给则跟当前口径")
	f.StringVar(&exclFile, "exclude-file", "", "排除表（默认 <清单目录>/exclude-sessions.txt，解析成绝对路径）")
	f.StringVar(&excludeSince, "exclude-since", "", "只召回早于该时间的会话（冻结口径对照；成绩记 mode=since-<日期-时分>，默认不搬回活库）")
	f.BoolVar(&promoteLive, "promote", false, "即使用了 --exclude-since 也把成绩搬回活库（记成 mode=since-<日期-时分>，单独成组，不覆盖默认 mode 的地板行）")
	f.BoolVar(&dry, "dry", false, "只打印会跑什么（集/档位/快照目录），不冻结不评测")
	f.BoolVar(&quiet, "quiet", false, "只保留每集合计行 + ⚠/跳过/口径类警告，其余明细丢掉（非 quiet 原样输出）")
	return c
}

// autoBenchReport 把子命令输出整理成要打的文本。
//
// quiet（maintain 用）只保留七类行：每集「合计」、失败、⚠ 开头（机器负载 / 重排被拦、
// 降级）、「跳过」、「未计入分母」、「不可归因」—— 前两类回答"跑出多少"，后四类回答
// "这组数可不可信"，后台日志两样都要有；另加 `[doc]`（文档集的成绩行，见 docTotalLine：
// 它把「合计」那格换成了 hit@1/3/8 的数字，**不含「合计」字样**，只靠上面那六类会被整行过滤掉）。
// 其余明细（分类表、漏召归因）丢掉；非 quiet 原样输出。
func autoBenchReport(buf string, quiet bool) string {
	if !quiet {
		return buf
	}
	var keep []string
	for _, ln := range strings.Split(buf, "\n") {
		t := strings.TrimSpace(ln)
		// 「这组数可不可信」的判断依据不能丢：⚠（机器忙 / 重排被拦 / 重排降级）与
		// 「跳过 N 条」「未计入分母」这类口径行，正是后台日志最该留的东西。
		switch {
		case t == "":
		case strings.HasPrefix(t, "⚠"):
			keep = append(keep, ln)
		case strings.Contains(t, "合计"):
			keep = append(keep, ln)
		case strings.Contains(t, "[doc]"):
			// 文档集的合计行被 docTotalLine 改写成 `doc-30.jsonl [doc] 11/19/26 MRR 0.52（…）`，
			// 里面没有「合计」二字 —— 不单列这一条，quiet 下这套集就彻底从后台日志里消失。
			keep = append(keep, ln)
		case strings.Contains(t, "失败"):
			keep = append(keep, ln)
		case strings.Contains(t, "跳过"):
			keep = append(keep, ln)
		case strings.Contains(t, "未计入分母"):
			keep = append(keep, ln)
		case strings.Contains(t, "不可归因"):
			keep = append(keep, ln)
		}
	}
	if len(keep) == 0 {
		return ""
	}
	return strings.Join(keep, "\n") + "\n"
}

// resolveEvalSetsDir 找 `--all` 的评测集目录。
//
// 优先显式 --dir；否则依次试 cwd/bench/golden、从 cwd 逐级向上、库同目录 ——
// maintain / cron / UI 的脱离进程 cwd 不保证是仓库根（2026-12-08 审查：在 /tmp 跑
// `bench auto --all` 直接失败，而提示里连 --dir 都没提）。返回空串时带上试过的路径。
func resolveEvalSetsDir(explicit, dbPath string) (string, []string) {
	var tried []string
	try := func(p string) (string, bool) {
		if p == "" {
			return "", false
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", false
		}
		tried = append(tried, abs)
		if _, err := os.Stat(filepath.Join(abs, "eval-sets.txt")); err == nil {
			return abs, true
		}
		return "", false
	}
	if explicit != "" {
		if d, ok := try(explicit); ok {
			return d, tried
		}
		return "", tried
	}
	if cwd, err := os.Getwd(); err == nil {
		dir := cwd
		for i := 0; i < 8; i++ { // 最多爬 8 级（/a/b/c 这种层级足够）
			if d, ok := try(filepath.Join(dir, "bench", "golden")); ok {
				return d, tried
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if d, ok := try(filepath.Join(dir, "bench", "golden")); ok {
			return d, tried
		}
	}
	return "", tried
}

// parseBenchTiers 解析 --tiers：空 = 沿当前口径（返回 [""]），否则只接受 base / pro。
//
// 为什么默认不是"两档都跑"：maintain 的定期评测与界面的「跑一次」本来就跟着进程档位走
// （确认页明确写着"成绩记这一档"）。钉地板（发版后重钉）才需要 --tiers base,pro。
func parseBenchTiers(csv string) ([]string, error) {
	if strings.TrimSpace(csv) == "" {
		return []string{""}, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, t := range strings.Split(csv, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		// 用 tier.Parse 而不是裸比较：档位的合法取值只有能力表那一处说了算
		// （包外裸比较会被 TestNoRawTierCompare 拦下，也避免"加了新档位这里不跟"）。
		if _, err := tier.Parse(t); err != nil {
			return nil, fmt.Errorf("--tiers 只能是 base / pro（拿到 %q）", t)
		}
		t = strings.ToLower(t)
		if seen[t] {
			continue // `--tiers base,base` 不该把同一档跑两遍（后者只会覆盖前者）
		}
		seen[t] = true
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--tiers 不能为空（给 base,pro 或干脆不给）")
	}
	return out, nil
}

// tierSuffix / tierLabel 只用于打日志（不给档位时用"当前档位"）。
func tierSuffix(tiers []string) string {
	if len(tiers) == 1 && tiers[0] == "" {
		return "（当前档位）"
	}
	return "（两档：" + strings.Join(tiers, " / ") + "）"
}

// tierLabelAll 给 --dry 这类"先说清楚"的地方用：把档位列表说成人话。
func tierLabelAll(tiers []string) string {
	if len(tiers) == 1 && tiers[0] == "" {
		return "当前档位（MNEMO_TIER / 库 meta）"
	}
	return strings.Join(tiers, " / ")
}

func tierLabel(t string) string {
	if t == "" {
		return "当前档位"
	}
	return "tier=" + t
}

// pruneBenchSnapshots 只留最近 keep 份**自动评测快照**（bench-auto-*.db）。
//
// 两个边界（2026-12-08 审查）：
//   - 只碰自己的文件名族 `bench-auto-*.db`。它与周任务的 `mnemo-*.db` glob **互斥** ——
//     光是不叫 mnemo- 还不够只靠我们自己约定：周任务的 find 不看引用关系。
//   - 被 bench_results 引用的快照一律不删（db_snapshot 指向它，删了地板行就指向空气）。
func pruneBenchSnapshots(dir string, keep int, current, liveDB string) {
	referenced, ok := snapshotsReferencedBy(liveDB)
	if !ok {
		return // 读不到引用关系就不删（宁可多占磁盘，也不删掉证据）
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range ents {
		n := e.Name()
		if !e.IsDir() && strings.HasPrefix(n, "bench-auto-") && strings.HasSuffix(n, ".db") {
			names = append(names, n)
		}
	}
	if len(names) <= keep {
		return
	}
	sort.Strings(names)
	for _, n := range names[:len(names)-keep] {
		p := filepath.Join(dir, n)
		if p == current || referenced[p] {
			continue
		}
		for _, suf := range []string{"", "-wal", "-shm", ".snapshot"} {
			_ = os.Remove(p + suf)
		}
	}
}

// snapshotsReferencedBy 活库成绩行里记着的快照路径（绝对路径集合）。
// 读不到就返回 ok=false —— 调用方据此跳过清理。
func snapshotsReferencedBy(dbPath string) (map[string]bool, bool) {
	referenced := map[string]bool{}
	db, err := store.OpenRead(dbPath)
	if err != nil {
		return referenced, false
	}
	defer db.Close()
	rows, err := db.LatestBenchResults()
	if err != nil {
		return referenced, false
	}
	for _, r := range rows {
		if r.Snapshot != "" {
			if abs, aerr := filepath.Abs(r.Snapshot); aerr == nil {
				referenced[abs] = true
			} else {
				referenced[r.Snapshot] = true
			}
		}
	}
	return referenced, true
}
