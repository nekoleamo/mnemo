// mnemo 命令行入口。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// version 由 -ldflags "-X main.version=..." 覆盖（发布脚本按 git tag 注入）；
// 不带 ldflags 直接 go build 时是开发版号。
var (
	version = "0.0.1-dev"
	commit  = "none"
	builtAt = "unknown"
)

func main() {
	// 单二进制常驻目标 ≤20MB：把 Go 堆软上限钉在 96MiB（宿主要求，见资源预算）。
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(96 << 20)
	}
	// 档位环境变量写错就警告一次：`MNEMO_TIER=PROX` / `=prod` 会被 Resolve 静默回落 base
	// （回落本身是刻意的，见 tier.TestResolveEnvOverridesDB），但"我明明设了 pro"是最难查的形态。
	// 只在这里提示，不放进 Resolve：那条路每个查询都会走，警告会把 stderr 刷满。
	if v := strings.TrimSpace(os.Getenv("MNEMO_TIER")); v != "" {
		if _, err := tier.Parse(v); err != nil {
			fmt.Fprintf(os.Stderr, "mnemo: 忽略 MNEMO_TIER=%q（%v），按库里的档位运行\n", v, err)
		}
	}
	// 能力总开关：`MNEMO_CAP_<KEY>=0` 关掉一整条能力。零模型能力不看档位，
	// 所以在这里把它们的旋钮一次性置 0（否则"我关掉了"只是句空话）。
	for _, k := range tier.ApplyKillSwitches(os.Setenv) {
		fmt.Fprintf(os.Stderr, "mnemo: 已关闭能力 %s（%s）：%d 个旋钮置 0（%s），子进程继承\n",
			k.Key, k.Name, len(k.Env), strings.Join(k.Env, ", "))
	}
	if err := rootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "mnemo:", err)
		os.Exit(1)
	}
}

// dataRootFlag --root 的值（主命令的持久 flag，解析后写入）。
//
// 为什么不是直接把 --root 交给各命令自己拼：--db 的默认值在 cobra 构造命令时就定了（早于 flag 解析），
// 所以 --root 必须在 PersistentPreRunE 里回写到未显式指定的 --db 上（见 rootCmd）。
var dataRootFlag string

// dataRoot 数据目录：--root > $MNEMO_HOME > ~/.mnemo。
//
// 三个入口共用同一份解析：库文件、域包目录（internal/domain 读 MNEMO_HOME）、
// 备份/同步都不应该各自拼一份。
func dataRoot() string {
	if dataRootFlag != "" {
		return dataRootFlag
	}
	if v := strings.TrimSpace(os.Getenv("MNEMO_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Join(home, ".mnemo")
}

func rootCmd() *cobra.Command {
	var root string
	c := &cobra.Command{
		Use:           "mnemo",
		Short:         "本地优先的 agent 记忆层",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	c.PersistentFlags().StringVar(&root, "root", "", "数据目录（默认 ~/.mnemo，等价于 $MNEMO_HOME）")
	// --root 以前声明了但从未被读（静默无效）。现在它在解析后被回写到所有命令的 --db 默认值上：
	// 用户没显式写 --db 时才改（显式 --db 永远优先）。
	//
	// 只有**显式 --root** 才回写：没给 --root 时 --db 的默认值已经由 defaultDB() 算好
	// （含 $MNEMO_DB / $MNEMO_HOME），这里再拼一次会把 $MNEMO_DB 盖成 ~/.mnemo（2026-11-26 的洞）。
	c.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if root = strings.TrimSpace(root); root != "" {
			dataRootFlag = root
			if f := cmd.Flags().Lookup("db"); f != nil && !f.Changed {
				if err := f.Value.Set(filepath.Join(dataRoot(), "mnemo.db")); err != nil {
					return fmt.Errorf("解析 --root 失败: %w", err)
				}
			}
		}
		return nil
	}
	c.Version = version
	c.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "打印版本与构建信息",
		Run: func(cmd *cobra.Command, _ []string) {
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "mnemo %s (schema v%d)\n", version, store.SchemaVersion)
			fmt.Fprintf(out, "commit %s  built %s  %s/%s\n", commit, builtAt, runtime.GOOS, runtime.GOARCH)
		},
	})
	c.AddCommand(indexCmd())
	c.AddCommand(maintainCmd())
	c.AddCommand(recallCmd())
	c.AddCommand(timelineCmd())
	c.AddCommand(titleCmd())
	c.AddCommand(reflectCmd())
	c.AddCommand(initCmd())
	c.AddCommand(setupCmd())
	c.AddCommand(statusCmd())
	c.AddCommand(doctorCmd())
	c.AddCommand(mcpCmd())
	c.AddCommand(benchCmd())
	c.AddCommand(synthCmd())
	c.AddCommand(vectorCmd())
	// inject 退到第二屏：它是 harness 钩子每轮拉的入口，人几乎不手敲（0.3 s 超时那条路径）。
	// 腾出来的首屏名额给 `ui`（人主动打开的只读界面）。
	c.AddCommand(noteCmd())
	c.AddCommand(pageCmd())
	c.AddCommand(docCmd())
	c.AddCommand(configCmd())
	c.AddCommand(sessionsCmd())
	c.AddCommand(forgetCmd())
	c.AddCommand(restoreCmd())
	c.AddCommand(redactCmd())
	c.AddCommand(dbCmd())
	c.AddCommand(syncCmd())
	// 第二屏：藏在 --help 之外，但 `mnemo <cmd>` 照旧可用（mnemo advanced 会列出来）
	// card 摆放进来是因为 2026-11-26 加 restore（被替换掉的原文）后首屏到 27 条：
	// 卡是**派生层**，`maintain` 会重建、召回/注入会消费，人不需要直接调 —— 比 restore 更适合第二屏。
	// src 也放第二屏：退役一个采集源是"一次性运维动作"，人不会天天敲；
	// 但 doctor 报"源停更"时会给 mnemo src 的命令，找得到。
	c.AddCommand(hideCmd(blobCmd()), hideCmd(ingestCmd()), hideCmd(domainCmd()),
		hideCmd(modelCmd()), hideCmd(feedbackCmd()), hideCmd(cardCmd()),
		hideCmd(injectCmd()), hideCmd(srcCmd()), hideCmd(deepCmd()), hideCmd(factCmd()),
		hideCmd(llmCmd()), hideCmd(digestCmd()), hideCmd(exportCmd()), hideCmd(entCmd()), hideCmd(archiveCmd()), advancedCmd())
	// ui 是首屏的一员：它已经是"人会主动敲"的命令（M1 只读界面），藏起来等于藏了唯一的人机入口。
	c.AddCommand(uiCmd())
	return c
}

// hideCmd 把一个命令从 `--help` 首屏摘掉（**仍然可用**，只是不列出来）。
//
// 为什么（F3 的口径）：`--help` 是新用户的第一屏，31 条平铺里混着五条"平时用不到"的。
// 隐藏之后首屏 26 条（含 completion/help/version），而这五条照旧 `mnemo blob …` 可用。
func hideCmd(sub *cobra.Command) *cobra.Command {
	sub.Hidden = true
	return sub
}

// advancedCmd 把"第二屏"的命令列出来（自己也隐藏，否则首屏又回到 27 条）。
//
//	blob     读回某个事件的完整原文（agent 偶尔用，人几乎不用）
//	card     会话卡：派生层，maintain 会重建（人不需要直接调）
//	ingest   任意 harness 的 turn 流手工写入（正常走 index / setup）
//	domain   域包（zh-coding 等）：只在造评测集/定制域时用
//	model    模型统一配置：装完就设一次
//	feedback 零命中查询统计（排障用）
func advancedCmd() *cobra.Command {
	var names = []struct{ name, desc string }{
		{"blob", "读回某个事件的完整原文（外置正文）"},
		{"inject", "压成一小段注入文本（给 harness 钩子，人不用手敲）"},
		{"ingest", "任意 harness 的 turn 流手工写入（NDJSON）"},
		{"domain", "域包：ls / show / validate / new / use"},
		{"model", "模型统一配置：ls / set / on / off / test"},
		{"feedback", "反馈摘要：零命中查询 / 被反复问的查询"},
		{"card", "会话卡：title/结论/文件/命令（maintain 会重建）"},
		{"src", "采集源：ls / add（登记自定义源）/ disable / enable（退役一个源用 disable，别删源）"},
		{"deep", "深挖重排的运维面：deep cache（离线预计算高频查询，缓存命中省一次模型往返）"},
		{"fact", "事实层：build（两段式抽取）/ ls / rm / stats（只进 reflect，不参与召回）"},
		{"llm", "两段式模型能力的自动化：status（缺什么/待处理多少）· run（export → 你的 llm_cmd → import）"},
		{"export", "把结论层导出成 markdown（笔记/页/事实，带 frontmatter；只读，可 git 可 diff）"},
	}
	return &cobra.Command{
		Use:    "advanced",
		Short:  "第二屏命令（blob / ingest / domain / model / feedback / card / src / deep / fact / llm）：不算首屏，但都能直接用",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, "这些命令不在首屏（mnemo --help），但用法与普通命令一样：")
			fmt.Fprintln(out)
			for _, n := range names {
				fmt.Fprintf(out, "  mnemo %-9s %s\n", n.name, n.desc)
			}
			return nil
		},
	}
}
