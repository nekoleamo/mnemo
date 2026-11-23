package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// titleCmd 标题伪文档（v9）：派生层，给复述类召回用的独立通道。
//
// 为什么单独一条命令而不是藏进 index：`index` 只在会话数变化时自动重建（快、幂等），
// 但用户可能改了标题识别规则、或者只想验证"这条通道到底命中什么"——
// 那时需要一个能单独重跑的入口。与 `card build` / `vector build` 同一档。
func titleCmd() *cobra.Command {
	var (
		dbPath string
		quiet  bool
	)
	c := &cobra.Command{
		Use:    "title",
		Short:  "标题伪文档：重建复述类召回用的标题索引（派生层，可随时重跑）",
		Hidden: true, // 第二屏：日常由 index/maintain 自动维护
	}
	build := &cobra.Command{
		Use:   "build",
		Short: "从 sessions.title 重建标题伪文档（毫秒级，幂等）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			before, total, _ := db.TitleCoverage()
			n, err := db.RebuildSessionTitles()
			if err != nil {
				return err
			}
			if quiet {
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "标题伪文档 %d/%d 个会话（重建前 %d 条）\n", n, total, before)
			fmt.Fprintln(cmd.OutOrStdout(), "通道：只服务纯中文长问句（闸门 MNEMO_TITLE_LANE_GATE），名次层重排（MNEMO_PRIOR_TITLE_LANE=1.0）")
			return nil
		},
	}
	build.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	build.Flags().BoolVar(&quiet, "quiet", false, "不打印结果")
	c.AddCommand(build)
	return c
}
