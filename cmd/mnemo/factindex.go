package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/vecmath"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// factIndexCmd 给 active 事实建向量（R1 的前置：结论层进召回必须先有向量）。
//
// 为什么不在 `mnemo fact build` 里顺手做：那是**模型抽取**（pro 档、每次几秒~几分钟），
// 而向量化是纯 CPU + 一次 embedding 往返（本机 796 条 ≈ 40 s），两者的失败模式与重跑成本都不同。
// 也正因为要能重跑，它必须幂等：模型没换就跳过，换模型（向量空间变了）必须整表重来。
func factIndexCmd() *cobra.Command {
	var dbPath string
	var force, asJSON bool
	var batch int
	c := &cobra.Command{
		Use:   "index",
		Short: "给 active 事实建向量（结论层进召回的前置；幂等，换模型自动重来）",
		Long: `把每条 active 事实的正文编码进 embeddings（chunk_kind='fact'），供召回的事实路使用。

为什么需要：facts 796 条覆盖 417/602 会话，但注入里**一条都没出现过** —— 正文是中文结论，
问题多是英文/复述问法，词法通道天然打不中。建了向量之后，` + "`MNEMO_PRIOR_FACT`" + `
（默认 0）一开，注入就能多一条"结论行"。

  mnemo fact index                 # 幂等：模型没换、覆盖够就跳过
  mnemo fact index --force         # 强制重算（换了 embedding 模型必须这样跑一次）
  mnemo fact index --batch 16

代价：本机 Qwen3-Embedding-0.6B，796 条 ≈ 40 s；库里只多 ~800 KB（int8 量化）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			cfg := retrieve.ResolveEmbed(db)
			if !cfg.Configured() {
				return fmt.Errorf("没有可用的 embedding 目标（配 MNEMO_EMBED_URL，或让库内 embed_url 指到本机 18201）")
			}
			embedded, active, curModel, err := db.FactVectorStats()
			if err != nil {
				return err
			}
			if asJSON && false {
				_ = asJSON // 目前只出文本；保留开关位，脚本用 `--format json` 的老习惯不在这里复制
			}
			if !force && curModel == cfg.Model && embedded >= active {
				fmt.Fprintf(out, "已是最新：%d/%d 条事实有向量（模型 %s）\n", embedded, active, cfg.Model)
				return nil
			}
			facts, err := db.ActiveFacts("") // 空 project = 全库
			if err != nil {
				return err
			}
			if len(facts) == 0 {
				fmt.Fprintln(out, "没有 active 事实（先 mnemo fact build 抽一批）")
				return nil
			}
			if curModel != "" && curModel != cfg.Model {
				fmt.Fprintf(out, "换过 embedding 模型（%s → %s）：向量空间不同，整表重算\n", curModel, cfg.Model)
				force = true
			}
			timeout := 3 * time.Second // 离线批处理：单批超时给足（在线召回才用 300 ms）
			client := vector.New(cfg.URL, cfg.Model, timeout).WithKey(cfg.Key)
			if batch <= 0 {
				batch = 24
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			done, dim := 0, 0
			start := time.Now()
			for i := 0; i < len(facts); i += batch {
				end := i + batch
				if end > len(facts) {
					end = len(facts)
				}
				texts := make([]string, 0, end-i)
				for _, f := range facts[i:end] {
					texts = append(texts, factEmbedText(f))
				}
				vecs, err := client.Embed(ctx, texts)
				if err != nil {
					return fmt.Errorf("第 %d~%d 条编码失败: %w", i+1, end, err)
				}
				if len(vecs) != len(texts) {
					return fmt.Errorf("返回 %d 条向量，请求 %d 条", len(vecs), len(texts))
				}
				rows := make([]store.FactVectorRow, 0, len(vecs))
				for j, v := range vecs {
					if dim == 0 {
						dim = len(v)
					}
					q, scale := vecmath.QuantizeNormalized(v)
					rows = append(rows, store.FactVectorRow{FactID: facts[i+j].ID, Vec: q, Scale: scale})
				}
				if err := db.SaveFactVectors(cfg.Model, rows, true); err != nil {
					return err
				}
				done += len(rows)
				if done%240 == 0 {
					fmt.Fprintf(out, "  …%d/%d\n", done, len(facts))
				}
			}
			fmt.Fprintf(out, "已编码 %d 条事实（模型 %s，%d 维，%.1f s）\n", done, cfg.Model, dim, time.Since(start).Seconds())
			fmt.Fprintln(out, "结论行已可用（MNEMO_PRIOR_FACT 默认 0.3）：`mnemo bench factlane` 看命中，`MNEMO_PRIOR_FACT=0` 回滚")
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&force, "force", false, "强制重算（换 embedding 模型后必须跑）")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出（预留）")
	c.Flags().IntVar(&batch, "batch", 24, "每条请求编码多少条")
	return c
}

// factEmbedText 送去编码的文本：主题 + 结论。
//
// 只送 claim 会丢掉"这条事实在说什么"的指向（claims 常以"它/这套"开头 —— 模型抽取的通病），
// 而 subject_raw 往往就是那半句话的主语。两段拼起来才和查询问法是同一个语义层级。
func factEmbedText(f store.Fact) string {
	subj := strings.TrimSpace(f.SubjectRaw)
	claim := strings.TrimSpace(f.Claim)
	if subj == "" {
		return claim
	}
	if claim == "" {
		return subj
	}
	return subj + "：" + claim
}
