package main

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/reflect"
	"github.com/nekoleamo/mnemo/internal/store"
)

// reflectCmd 回答"当初为什么这么定"：把笔记/页/会话提纲按证据摆出来，**不生成综述**。
//
// 与"让模型写综述"的做法的差别写在 internal/reflect 的包注释里，核心三条：
// 零模型（base 档铁律）、可核对（每条带引用）、不冒"记错但很确定"的风险。
// 想要综述的：把这份证据包交给任何模型 —— 那属于 pro 档、可选。
func reflectCmd() *cobra.Command {
	var dbPath, project, format string
	var k, maxBytes, sessionDigest int
	c := &cobra.Command{
		Use:   "reflect <问题>",
		Short: "回答「当初为什么这么定」：抽取式摘要 + 笔记/页/会话证据（零模型）",
		Long: `把与问题相关的记忆按"结论 → 页 → 过程"摆成证据包，每条都带引用：

  [note:12]  笔记（我们定过什么）
  [page:1]   页（一个问题的常驻答案，成员是会话）
  [sess:01a0000f] 会话（这件事在哪次对话里发生，附提纲）

最前面还有一段**抽取式摘要**（最多 3 条结论句 + 引用）：句子直接从卡片摘要/笔记正文里取，
按与查询的重合度挑，与问题共享词太少的宁可不给（以免读起来像结论却是废话）。

**不做生成**：不调用任何模型，也不替用户下结论。技术事实请对着当前代码核一遍再用 ——
记忆是"当时怎么说的记录"，不是"现在的真相"。

想得到一段综述：把这份输出（或 --format json）交给任意模型即可，那是可选的动作。`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			q := joinArgs(args)
			res, err := reflect.Build(cmd.Context(), db, q, reflect.Opt{
				K: k, MaxBytes: maxBytes, SessionDigest: sessionDigest, Project: project,
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(out).Encode(res)
			}
			fmt.Fprint(out, reflect.Render(res))
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&project, "project", "", "项目偏向（空 = 不偏向）")
	f.IntVar(&k, "k", 10, "最多几条证据")
	f.IntVar(&maxBytes, "bytes", 2400, "正文上限（字节）")
	f.IntVar(&sessionDigest, "session-digest", 500, "每条会话证据的提纲字节数")
	f.StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

// joinArgs 把多个位置参数拼回一句话（reflect 的问题常常带空格，用户不会加引号）。
func joinArgs(args []string) string {
	out := ""
	for i, a := range args {
		if i > 0 {
			out += " "
		}
		out += a
	}
	return out
}
