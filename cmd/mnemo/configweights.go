package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// configWeightsCmd 查看/清空库内的先验权重（校准产物）。
//
// 为什么不给 `set`：权重是**整组**拟合出来的（坐标上升），手改单个数字大概率比默认值差。
// 要改就重跑 `mnemo bench calibrate --apply`（写库）或临时 export（进程级覆盖）。
func configWeightsCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "weights",
		Short: "看/清库内先验权重（mnemo bench calibrate --apply 的产物）",
		Long: `库内权重存在 meta.weights_json，优先级：环境变量 > 库内权重 > 代码默认。

为什么权重要在库里：环境变量只对当前 shell 生效，而 MCP 进程根本拿不到那份文件 ——
于是"校准过"和"实际召回用的"是两套数字，等于没校准。`,
	}
	c.AddCommand(configWeightsAllCmd())
	c.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "列出库内权重（json 输出）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			dbPath, _ := cmd.Flags().GetString("db")
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			w, err := db.Weights()
			if err != nil {
				return err
			}
			if len(w) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "库内没有权重（用代码默认先验；mnemo bench calibrate --apply 可写库）")
				return nil
			}
			keys := make([]string, 0, len(w))
			for k := range w {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(cmd.OutOrStdout(), "%s = %g\n", k, w[k])
			}
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use:   "clear",
		Short: "删掉库内权重（回到代码默认先验）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			dbPath, _ := cmd.Flags().GetString("db")
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := db.ClearWeights(); err != nil {
				return err
			}
			retrieve.LoadWeights(db)
			fmt.Fprintln(cmd.OutOrStdout(), "已清空库内权重（回到代码默认先验）")
			return nil
		},
	})
	for _, sub := range c.Commands() {
		if sub.Flags().Lookup("db") == nil {
			sub.Flags().String("db", defaultDB(), "数据库路径")
		}
	}
	return c
}

// applyWeights 把校准结果写进库（`bench calibrate --apply`）。
func applyWeights(db *store.DB, w map[string]float64) error {
	if err := db.SetWeights(w); err != nil {
		return err
	}
	retrieve.LoadWeights(db) // 本进程立刻生效（后面的 eval/打印用的就是新权重）
	return nil
}

// configWeightsAllCmd `config weights all`：把**全部**旋钮打出来（不只是写库过的那几个）。
//
// 这是 F2 的发现性落点：以前"有哪些旋钮"只能靠 rg 代码库，现在一条命令。
// 生效值按真实优先级解析：环境变量 > 库内 meta > 代码默认；`来源` 那列说明为什么是这个值。
func configWeightsAllCmd() *cobra.Command {
	var dbPath, channel string
	var asJSON bool
	c := &cobra.Command{
		Use:   "all",
		Short: "打印全部排序旋钮（key / 通道 / 默认 / 生效值 / 来源）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			installed, err := db.Weights()
			if err != nil {
				return err
			}
			type row struct {
				Key     string `json:"key"`
				Channel string `json:"channel"`
				Default string `json:"default"`
				Value   string `json:"value"`
				Source  string `json:"source"` // env | meta | default
				Doc     string `json:"doc"`
			}
			var rows []row
			for _, w := range retrieve.Weights() {
				if channel != "" && w.Channel != channel {
					continue
				}
				val, src := w.Default, "default"
				if v, ok := os.LookupEnv(w.Key); ok && strings.TrimSpace(v) != "" {
					val, src = strings.TrimSpace(v), "env"
				} else if v, ok := installed[w.Key]; ok {
					val, src = strconv.FormatFloat(v, 'g', -1, 64), "meta"
				}
				doc := w.Doc
				// 只有 calibRanges 里的键会被 `bench calibrate` 拟合；`MNEMO_RERANK_URL` 这类
				// 端点/闸门只是**登记**在注册表里（为了过 TestRegistryCoversCode），
				// 标出来免得下一个人以为它们也是"权重"、去 calibrate 里找。
				if _, ok := retrieve.CalibRangeOf(w.Key); !ok {
					doc += "（不参与 calibrate）"
				}
				rows = append(rows, row{w.Key, w.Channel, w.Default, val, src, doc})
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(jsonSlice(rows))
			}
			cur := ""
			for _, r := range rows {
				if r.Channel != cur {
					fmt.Fprintf(out, "\n[%s]\n", r.Channel)
					cur = r.Channel
				}
				mark := " "
				if r.Source != "default" {
					mark = "*"
				}
				fmt.Fprintf(out, "%s %-28s %-8s = %-8s  %s\n", mark, r.Key, r.Default, r.Value, r.Doc)
			}
			fmt.Fprintln(out, "\n（`*` = 被环境变量或库内权重覆盖；mnemo config weights ls 看库内写了哪些）")
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&channel, "channel", "", "只看某个通道（融合/先验/笔记/页/会话卡/文档/向量/环境）")
	f.BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}
