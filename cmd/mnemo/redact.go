package main

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/redact"
	"github.com/nekoleamo/mnemo/internal/store"
)

// redactCmd 存量明文凭据的扫描与清理。
//
// 为什么需要它：新事件在入库时就被打码了（store.InsertEvents），但**老库**里已经躺着的
// 明文不会自己消失 —— 那些是打码上线之前的会话。命令分两档：
//
//	默认     只扫不改，报"哪张表命中多少、哪类凭据"，供审计与拍板；
//	--apply  真的改写（连 text_norm/text_bigram 一起重算，FTS/trigram 触发器同步）。
//
// 为什么不做成维护里自动改：打码是改写用户数据。自动改写用户语料这种动作，
// 最多只能在"用户可以一键撤销/可控"的前提下做 —— 而现在没有撤销通道，
// 所以清理必须是一次显式命令。维护只做**只读**的增量扫描（见 maintain.go 第 9 步）。
func redactCmd() *cobra.Command {
	var dbPath string
	var apply, asJSON bool
	var eventLimit, sample int
	c := &cobra.Command{
		Use:   "redact",
		Short: "扫描（默认）/ 打码（--apply）库里已有的明文凭据",
		Long: `扫描并打码库里已经存在的明文凭据（key / token / 私钥 / URL 口令）。

新事件在入库时就打码了，这个命令是给**老库**用的：
  先看：mnemo redact              # 只数不改，报哪张表命中多少
  再改：mnemo redact --apply      # 改写 text + text_norm/text_bigram（FTS 触发器同步）

打码会保留前后各几位（` + "`sk-1…f9a2`" + `），排障时能认出"这里原本有个 key"。
关掉入库打码：MNEMO_REDACT=0（那之后新事件又会原样进库）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rep, err := db.RedactScan(apply, eventLimit, sample)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}
			names := make([]string, 0, len(rep.Tables))
			for n := range rep.Tables {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				t := rep.Tables[n]
				if apply {
					fmt.Fprintf(out, "  %-16s 扫 %6d 行 · 命中 %4d 行 · 改写 %4d 行 · 打码 %4d 处\n",
						n, t.Scanned, t.Hit, t.Rows, t.Masks)
				} else {
					fmt.Fprintf(out, "  %-16s 扫 %6d 行 · 命中 %4d 行\n", n, t.Scanned, t.Hit)
				}
			}
			if len(rep.ByPattern) > 0 {
				keys := make([]string, 0, len(rep.ByPattern))
				for k := range rep.ByPattern {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				fmt.Fprint(out, "  命中类型：")
				for i, k := range keys {
					if i > 0 {
						fmt.Fprint(out, " · ")
					}
					fmt.Fprintf(out, "%s×%d", k, rep.ByPattern[k])
				}
				fmt.Fprintln(out)
			}
			for _, s := range rep.Samples {
				fmt.Fprintf(out, "  样本 %s\n", s)
			}
			// 全量 --apply 成功之后，"累计命中"必须归零（游标保留）：清理是整库的，
			// 不清这个数 doctor 会一直拿"上次扫到 N 处明文"这个过期数字报警。
			// 只扫前 N 条（--events）时不动它 —— 那种情况库里确实还有没扫到的部分。
			if apply && eventLimit == 0 {
				if cursor, _, _, perr := db.RedactProgress(); perr == nil {
					_ = db.MarkRedactScanned(cursor, 0)
				}
			}
			if rep.Hits == 0 {
				fmt.Fprintln(out, "没有发现明文凭据（打码入库从新事件起已生效；老事件扫过是干净的）")
				return nil
			}
			if apply {
				fmt.Fprintf(out, "已打码 %d 处。建议复核：mnemo doctor\n", rep.Hits)
			} else {
				fmt.Fprintf(out, "发现 %d 处明文。真要改：mnemo redact --apply（不可回滚，先备份库文件）\n", rep.Hits)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&apply, "apply", false, "真的改写（默认只扫不改）")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	c.Flags().IntVar(&eventLimit, "events", 0, "只扫前 N 条事件（0 = 全扫）")
	c.Flags().IntVar(&sample, "sample", 0, "每张表打印 N 段**已打码**上下文（判断真凭据还是误伤）")
	return c
}

// redactEnabledNote 给 doctor 用的一句话（打码是否开着）。
func redactEnabledNote() string {
	if redact.Enabled() {
		return "入库打码：开"
	}
	return "入库打码已关闭（MNEMO_REDACT=0）"
}
