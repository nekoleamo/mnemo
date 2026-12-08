package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/adapters/sources"
	"github.com/nekoleamo/mnemo/internal/store"
)

// srcCmd 采集源管理：退役一个源（换 harness、不再导出）时用它，而不是删源、也不是手改库。
//
// 为什么需要（实测：2026-11-27）：某个采集源停更后（如归档导入的历史数据），
// doctor 每天报一条"源停更 25 小时"，而**没有任何命令能把它停掉** ——
// 删源行会被 sessions 的外键挡住（历史会话还指着它），手改 meta/库又不是个正经做法。
// doctor 本来就认 enabled=0（只说一句"已停用"），缺的只是一个入口。
func srcCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "src",
		Short: "采集源：列出 / 新增 / 停用 / 启用（退役用「停用」，别删源）",
		Long: `采集源管理。

  mnemo src ls                  # id / 状态 / 根目录 / 会话数 / 上次成功
  mnemo src disable <源 id>         # 停用：数据留着，index/doctor 不再追它
  mnemo src enable <源 id>          # 反悔了就启用

为什么是"停用"不是"删"：sessions 表用外键指着源，删行会被挡住；
而停用之后 doctor 只说一句"已停用"，不会每天报"源停更"。`,
		Args: cobra.NoArgs,
	}
	c.PersistentFlags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")

	c.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "列出采集源与健康状态",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			srcs, err := db.SourceHealthAll()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(srcs) == 0 {
				fmt.Fprintln(out, "没有任何采集源（mnemo setup / mnemo index --source pi --root …）")
				return nil
			}
			fmt.Fprintf(out, "%-16s %-6s %-8s %-22s %s\n", "id", "状态", "会话", "上次成功", "根目录")
			for _, s := range srcs {
				state := "启用"
				if !s.Enabled {
					state = "停用"
				}
				last := "从未"
				if s.LastOKAt > 0 {
					last = agoText(s.LastOKAt)
				}
				// 根目录不在 SourceHealthAll 里，单读一次（源很少，几条 SELECT 无所谓）
				root := ""
				if all, err := db.SourcesAll(); err == nil {
					for _, a := range all {
						if a.ID == s.ID {
							root = a.Root
						}
					}
				}
				fmt.Fprintf(out, "%-16s %-6s %-8d %-22s %s\n", s.ID, state, s.Sessions, last, oneLine(root, 60))
			}
			return nil
		},
	})

	toggle := func(on bool) *cobra.Command {
		use, short := "disable <id>", "停用采集源（数据与游标都留着）"
		if on {
			use, short = "enable <id>", "重新启用采集源"
		}
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				id := strings.TrimSpace(args[0])
				db, err := store.Open(dbPath)
				if err != nil {
					return err
				}
				defer db.Close()
				ok, err := db.SetSourceEnabled(id, on)
				if err != nil {
					return err
				}
				if !ok {
					var ids []string
					if all, err := db.SourcesAll(); err == nil {
						for _, a := range all {
							ids = append(ids, a.ID)
						}
					}
					return fmt.Errorf("没有 id=%q 这个源（有：%s）", id, strings.Join(ids, ", "))
				}
				out := cmd.OutOrStdout()
				if on {
					fmt.Fprintf(out, "已启用源 %s：下次 mnemo index / maintain 会继续追它\n", id)
				} else {
					fmt.Fprintf(out, "已停用源 %s：历史数据与游标都留着，index/doctor 不再追它（mnemo src enable %s 可恢复）\n", id, id)
				}
				return nil
			},
		}
	}
	c.AddCommand(srcAddCmd(&dbPath), &cobra.Command{
		Use:   "check",
		Short: "采集覆盖自查：每个已知 harness 的目录/登记/会话数",
		Args:  cobra.NoArgs,
		RunE:  srcCheckCmd(&dbPath).RunE,
	}, toggle(false), toggle(true))
	return c
}

// srcAddCmd 把"登记一个自定义采集源"从"手写 yaml"变成一条命令。
//
// 为什么要它（2026-12-06）：源由 yaml 声明（`~/.mnemo/sources/*.yaml`），但命令面只有
// ls/check/enable/disable —— 想加一个源（例如 wf 子会话）只能人手写 30 行映射规则，
// 而写错一个键位的后果是"索引成功、0 条会话"（静默）。这条命令生成一份**最小可用**的 yaml：
// 从内置源复制映射规则（目前就是 pi 的形状），只改 id / label / root。
func srcAddCmd(dbPath *string) *cobra.Command {
	var kind, root, id, base string
	var force bool
	c := &cobra.Command{
		Use:   "add --id <id> --root <目录> [--kind jsonl] [--base pi]",
		Short: "生成并登记一个自定义采集源（从内置源的映射规则复制）",
		Long: `在 ~/.mnemo/sources/<id>.yaml 写一份声明式源，并登记进库。

  mnemo src add --id wf --root ~/.pi/agent/local/wf/sessions --base pi
  mnemo src check                       # 看文件数 / 会话数 / 下一步

为什么要复制内置源的规则而不是让你从零写：映射规则（首行取 id、message 的哪一段是正文…）
是实测出来的，写错一个键的结果是"索引成功但 0 条会话"，而它不会报错。
--base 指向内置源（pi / claude / codex），生成出来的 yaml 你可以再手改。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id = strings.TrimSpace(id)
			if id == "" {
				return fmt.Errorf("要 --id <源 id>（小写字母/数字/-_）")
			}
			for _, r := range id {
				if !(r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
					return fmt.Errorf("源 id 只能用小写字母/数字/-_（拿到 %q）", id)
				}
			}
			root = strings.TrimSpace(root)
			if root == "" {
				return fmt.Errorf("要 --root <目录>（这个源的会话目录）")
			}
			if st, err := os.Stat(root); err != nil || !st.IsDir() {
				return fmt.Errorf("--root 不是目录：%s", root)
			}
			base = strings.TrimSpace(base)
			if base == "" {
				base = "pi"
			}
			doc, ok := sources.BuiltinYAML(base)
			if !ok {
				return fmt.Errorf("--base 只能是 pi / claude / codex（拿到 %q）", base)
			}
			// 改写头部三行：id / label / root（其余映射规则原样保留）
			out, err := rewriteSourceHeader(doc, id, root)
			if err != nil {
				return err
			}
			dir := sources.Dir()
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			path := filepath.Join(dir, id+".yaml")
			if _, err := os.Stat(path); err == nil && !force {
				return fmt.Errorf("%s 已存在（要覆盖加 --force）", path)
			}
			if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
				return err
			}
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := db.UpsertSource(store.Source{ID: id, Kind: kindOrDefault(kind), Root: root}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已生成 %s（base=%s，%d 行映射规则）并登记源 %s\n", path, base, strings.Count(out, "\n"), id)
			fmt.Fprintf(cmd.OutOrStdout(), "下一步：mnemo index --source %s  然后 mnemo src check\n", id)
			return nil
		},
	}
	c.Flags().StringVar(&id, "id", "", "源 id（写进 sessions.source_id）")
	c.Flags().StringVar(&root, "root", "", "源根目录（会话文件所在处）")
	c.Flags().StringVar(&kind, "kind", "jsonl", "采集类型（目前只有 jsonl）")
	c.Flags().StringVar(&base, "base", "pi", "复制哪个内置源的映射规则：pi / claude / codex")
	c.Flags().BoolVar(&force, "force", false, "覆盖已存在的 yaml")
	return c
}

func kindOrDefault(k string) string {
	if strings.TrimSpace(k) == "" {
		return "jsonl"
	}
	return strings.TrimSpace(k)
}

// rewriteSourceHeader 改 yaml 头部的 id / label / root 三行（映射规则一行不动）。
func rewriteSourceHeader(doc, id, root string) (string, error) {
	var out []string
	seen := map[string]bool{}
	for _, ln := range strings.Split(doc, "\n") {
		key := strings.SplitN(ln, ":", 2)[0]
		switch key {
		case "id":
			out = append(out, "id: "+id)
			seen["id"] = true
			continue
		case "label":
			out = append(out, "label: "+id)
			seen["label"] = true
			continue
		case "root":
			out = append(out, "root: "+root)
			seen["root"] = true
			continue
		case "env":
			// 自定义源不该继承内置源的 env（MNEMO_PI_ROOT 会把它指回 pi 的目录）
			continue
		}
		out = append(out, ln)
	}
	for _, k := range []string{"id", "label", "root"} {
		if !seen[k] {
			return "", fmt.Errorf("内置模板里没有 %s 行（源码变过？）", k)
		}
	}
	return strings.Join(out, "\n"), nil
}
