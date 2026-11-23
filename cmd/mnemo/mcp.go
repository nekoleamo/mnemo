package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/expose"
	"github.com/nekoleamo/mnemo/internal/store"
)

func mcpCmd() *cobra.Command {
	var dbPath string
	var printTools bool
	c := &cobra.Command{
		Use:   "mcp",
		Short: "MCP stdio 服务（单工具 mnemo）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if printTools {
				b, err := expose.ToolsListJSON()
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s\n# bytes=%d est_tokens≈%d\n", b, len(b), (len(b)+3)/4)
				return nil
			}
			// 库已存在就只读打开（mcp 是常驻进程，只提供召回，不需要写连接）；
			// 不存在才建库，把"只配了 MCP 的用户"带到首索引那条路上（见 maybeSpawnMaintain）。
			db, err := store.OpenRead(dbPath)
			if err != nil {
				db, err = store.Open(dbPath)
				if err != nil {
					return err
				}
			}
			defer db.Close()
			// 常驻进程启动时顺带保鲜一次（后台，不阻塞 MCP 握手）：MCP 生命周期常常比
			// 一次会话长得多，是"用户在用"的另一个可靠信号。
			go maybeSpawnMaintain(db, dbPath)
			// 写路径（mode=remember）需要写连接：expose 侧按需另开一条，这里只传库路径。
			srv := expose.NewWithPath(db, dbPath)
			defer srv.Close()
			return srv.Serve(context.Background(), os.Stdin, os.Stdout)
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&printTools, "print-tools", false, "只打印 tools/list 序列化结果")
	return c
}
