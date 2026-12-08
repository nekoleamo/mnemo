package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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
