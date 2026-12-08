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
	c := &cobra.Command{
		Use:   "auto --db <活库> (--files a,b | --set <集>)",
		Short: "后台自动评测：冻结快照 → 在快照上跑 → 成绩搬回活库",
		Long: `后台自动评测的入口（maintain / 界面用）：先冻结一份快照，再在快照上逐集评测，
最后把带版本印记的成绩搬回活库。

为什么不能在活库上直接跑：活库上有后台维护在重建页/卡、当前会话还在涨，
同一套集过一周就不再是同一批数（docs/实测与基线.md §0 纪律①）。

  mnemo bench auto --db ./mnemo.db --files a.jsonl,b.jsonl
  mnemo bench auto --db ./mnemo.db --set bench/golden/needles-950.jsonl`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var files []string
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
			out := cmd.OutOrStdout()

			// 1) 冻结快照（放到 weekly-snap：与周任务同一处，名片让 preflight 认得它）
			dir := filepath.Join(dataRoot(), "weekly-snap")
			snap := filepath.Join(dir, fmt.Sprintf("mnemo-%s-%d.db", time.Now().Format("20060102-150405"), os.Getpid()))
			ver, err := backupSnapshot(dbPath, snap)
			if err != nil {
				return fmt.Errorf("冻结快照失败：%w", err)
			}
			fmt.Fprintf(out, "已冻结快照 %s（schema v%d），在它上面跑 %d 套\n", filepath.Base(snap), ver, len(files))

			// 2) 快照上跑：走用户同一条 `bench sweep`（子 eval 各自 preflight + 落库 + 逐集趋势）
			args := []string{"bench", "sweep", "--db", snap, "--files", strings.Join(files, ","), "--save"}
			if quiet {
				args = append(args, "--quiet")
			}
			var buf strings.Builder
			sub := rootCmd()
			sub.SetOut(&buf)
			sub.SetErr(&buf)
			sub.SetArgs(args)
			if err := sub.ExecuteContext(cmd.Context()); err != nil {
				// 失败时把子命令输出吐出来（spawn 出去的进程里，这是我们唯一能留的证据）
				fmt.Fprint(cmd.ErrOrStderr(), buf.String())
				return fmt.Errorf("快照上评测失败（快照留着：%s）：%w", snap, err)
			}

			// 3) 搬回活库：promote 保留原 created_at 与原始 provenance（不在活库上重写历史）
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
			pruneBenchSnapshots(dir, 2, snap)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "活库路径（快照从它冻结）")
	f.StringVar(&filesCSV, "files", "", "逗号分隔的评测集（maintain 传过期的那几套）")
	f.StringVar(&setPath, "set", "", "单套评测集（界面「跑一次」用）")
	f.BoolVar(&quiet, "quiet", false, "只打汇总（不动子 eval 的逐集输出）")
	return c
}

// pruneBenchSnapshots 只留最近 keep 份快照（名字带时间戳，字典序 = 时间序）。
//
// 自动评测每周都会冻结一份 1 GB 级快照：不清理就是磁盘泄漏。只删这个名字族
// （mnemo-*.db + 它的 -wal/-shm/.snapshot），别的东西一概不碰。
func pruneBenchSnapshots(dir string, keep int, current string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range ents {
		n := e.Name()
		if !e.IsDir() && strings.HasPrefix(n, "mnemo-") && strings.HasSuffix(n, ".db") {
			names = append(names, n)
		}
	}
	if len(names) <= keep {
		return
	}
	sort.Strings(names)
	for _, n := range names[:len(names)-keep] {
		p := filepath.Join(dir, n)
		if p == current {
			continue
		}
		for _, suf := range []string{"", "-wal", "-shm", ".snapshot"} {
			_ = os.Remove(p + suf)
		}
	}
}
