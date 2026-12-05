package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/docs"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// docCmd 外部文档层：索引目录里的文本文件，供召回引用。
//
// 三条硬约束写在包文档里（internal/docs）：默认关、零模型、可删。
// 默认关的具体含义：召回侧权重 `MNEMO_PRIOR_DOC` 默认 0，注入了也不读 doc 层 ——
// 没打开就一个字节不进提示、一分钱不花。教训很具体：常驻/默认开的功能装了没人用，
// 却每轮都花预算 —— 所以这里的默认值只能是"关"。
// docVectorOn 文档段向量这条路**真的会跑**吗：档位允许 **且** 开关打开。
//
// 为什么两件事都要判（2026-12-05）：这里原来只查 `tier.Usable`（= pro 档允许不允许），
// 于是 `mnemo model off doc-vector` 对 doc find / bench doc / 增量建向量**全都不生效** ——
// 正是这个项目明令讨厌的"显示有、行为无"的假开关（`internal/tokenize` 的先例已经删过一次）。
// 接上之后默认改成开（`tier.doc-vector: Default true`），因为默认行为要与历史完全一致。
func docVectorOn(db *store.DB) bool {
	return tier.Usable(db, "doc-vector") && modelcfg.Enabled(db, "doc-vector")
}

func docCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "doc",
		Short: "外部文档层：索引目录文本文件（默认不参与召回/注入）",
		Long: `把目录里的文本文件切成段，进 FTS，供召回引用行号区间。

与另外两层的边界：
  doc   外部资料（仓库里的 md/go/配置）
  note  结论（我们定过什么）
  page  一段过程（这件事怎么发生的）

**默认关**：索引完也不会进召回/注入，要显式打开：
  MNEMO_PRIOR_DOC=0.3 mnemo recall "…"      # 召回侧加权
注入默认永远不读 doc 层（那是对话主链路，预算最先崩）。`,
	}
	c.AddCommand(docIndexCmd(), docLsCmd(), docStatsCmd(), docRmCmd(), docFindCmd(), docRootsCmd(), docVectorCmd())
	return c
}

// docRootsCmd 登记"自动索引的目录"—— 登记过的目录由 mnemo maintain 顺手增量索引。
//
// 为什么需要它：tail 模式默认开着，但库里没文档就永远是空的。让用户记住"每周手动 doc index"
// 是把保鲜外包给用户（和写 cron 一个毛病）。登记一次，之后跟着 maintain 走。
func docRootsCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "roots",
		Short: "登记自动索引的文档目录（maintain 会顺手增量索引它们）",
	}
	c.AddCommand(&cobra.Command{
		Use:   "add <dir>",
		Short: "登记一个目录",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(docRootsDB(cmd))
			if err != nil {
				return err
			}
			defer db.Close()
			abs, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			roots, err := db.DocRoots()
			if err != nil {
				return err
			}
			roots = append(roots, abs)
			if err := db.SetDocRoots(roots); err != nil {
				return err
			}
			all, _ := db.DocRoots()
			fmt.Fprintf(cmd.OutOrStdout(), "已登记 %s（当前 %d 个目录，维护时自动索引）\n", abs, len(all))
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use:   "rm <dir>",
		Short: "取消登记（不动已索引的数据；要删数据用 doc rm）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(docRootsDB(cmd))
			if err != nil {
				return err
			}
			defer db.Close()
			abs, _ := filepath.Abs(args[0])
			roots, _ := db.DocRoots()
			var kept []string
			for _, r := range roots {
				if r != abs && r != args[0] {
					kept = append(kept, r)
				}
			}
			if err := db.SetDocRoots(kept); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已取消登记（剩 %d 个）\n", len(kept))
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "看已登记的目录",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(docRootsDB(cmd))
			if err != nil {
				return err
			}
			defer db.Close()
			roots, err := db.DocRoots()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(roots) == 0 {
				fmt.Fprintln(out, "（没有登记目录；用 mnemo doc roots add <dir>，之后维护会自动索引）")
				return nil
			}
			for _, r := range roots {
				fmt.Fprintln(out, r)
			}
			return nil
		},
	})
	// 三个子命令共用 --db
	for _, sub := range c.Commands() {
		sub.Flags().String("db", defaultDB(), "数据库路径")
	}
	return c
}

// docRootsDB 取 roots 子命令的 --db。
func docRootsDB(cmd *cobra.Command) string {
	if f := cmd.Flags().Lookup("db"); f != nil {
		return f.Value.String()
	}
	return defaultDB()
}

func docIndexCmd() *cobra.Command {
	var dbPath string
	var includes, excludes []string
	var maxFileKB, chunkBytes, maxChunks int
	var dry, force bool
	c := &cobra.Command{
		Use:   "index <dir>",
		Short: "索引（或增量更新）一棵目录树",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			t0 := time.Now()
			res, err := docs.Index(db, docs.Opt{
				Root: args[0], Includes: includes, Excludes: excludes,
				MaxFileKB: maxFileKB, ChunkBytes: chunkBytes, MaxChunks: maxChunks, Dry: dry, Force: force,
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			prefix := ""
			if dry {
				prefix = "（dry-run）"
			}
			fmt.Fprintf(out, "%s索引 %s：新增 %d、更新 %d、跳过 %d（未变）、删除 %d，共 %d 段 / %.1f KB，用时 %s\n",
				prefix, args[0], res.Added, res.Updated, res.Skipped, res.Deleted,
				res.Chunks, float64(res.Bytes)/1024, time.Since(t0).Round(time.Millisecond))
			if len(res.SkippedDirs) > 0 && len(res.SkippedDirs) <= 5 {
				fmt.Fprintf(out, "排除的目录：%s\n", strings.Join(res.SkippedDirs, "、"))
			}
			if res.Added+res.Updated > 0 && !dry {
				fmt.Fprintln(out, "提示：默认不参与召回。要用：MNEMO_PRIOR_DOC=0.3 mnemo recall \"…\"")
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringSliceVar(&includes, "include", nil, "额外收录的扩展名（.vue,.proto）")
	f.StringSliceVar(&excludes, "exclude", nil, "额外排除的目录名（如 docs/archive）")
	f.IntVar(&maxFileKB, "max-file-kb", 1024, "单文件上限（KB）")
	f.IntVar(&chunkBytes, "chunk-bytes", 800, "单段目标字节数")
	f.IntVar(&maxChunks, "max-chunks", 400, "单文件最多切几段")
	f.BoolVar(&dry, "dry", false, "只看会改什么")
	f.BoolVar(&force, "force", false, "无视 mtime+size 全部重切（切段规则或派生列改过时必须用它）")
	return c
}

// docFindCmd 纯文档检索（不碰会话召回）。
//
// 为什么单独一个命令而不是并进 recall：两种查询意图不同 ——
// "我在哪份文档里见过这句话" vs "这事当时怎么定的"。
// 实测把文档段混进会话召回：doc 问题 0/10 → 5/10，但精确集 hit@1 858→783、notes-20 10→5。
func docFindCmd() *cobra.Command {
	var dbPath, format string
	var limit, bytes int
	var weight float64
	var vecTimeout time.Duration
	c := &cobra.Command{
		Use:   "find <查询>",
		Short: "在已索引的文档里找（纯文档检索，不碰会话召回）",
		Long: `在文档段里找"这句话出现在哪份文件的哪几行"。

与 recall 的分工：
  recall  会话记忆（做过什么、定过什么）
  doc find 外部资料（哪份文档/代码里写过这个）

结果带 文件:行号区间，可直接跳过去。

pro 档下默认再走一条向量路（跨语言/释义问靠它），两路加权 RRF 融合；
` + "`--w 0`" + ` 或 MNEMO_DOC_VECTOR=0 退回纯 FTS（输出与没这项能力时逐字节一致）。`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			q := strings.Join(args, " ")
			// 向量路的三个旋钮（档位 > 开关 > 权重）：base 档永不调模型，
			// 因为 base 的承诺就是"零模型"，一次误调就让那句话不可信。
			w := weight
			if w < 0 {
				w = envFloatDefault("MNEMO_DOC_VECTOR_W", 2.0)
			}
			if envIntOr("MNEMO_DOC_VECTOR", 1) == 0 {
				w = 0
			}
			info := docs.VecInfo{State: "skipped", Why: "off"}
			if w > 0 {
				// 两个闸都判（2026-12-05 修）：档位允许 **且** 开关打开。
				// 以前只查 tier.Usable，于是 `mnemo model off doc-vector` 对这条路完全不生效。
				switch {
				case !tier.Usable(db, "doc-vector"):
					w, info.Why = 0, "tier"
				case !modelcfg.Enabled(db, "doc-vector"):
					w, info.Why = 0, "off"
				}
			}
			if vecTimeout <= 0 {
				vecTimeout = time.Duration(envIntOr("MNEMO_DOC_VECTOR_TIMEOUT_MS", 300)) * time.Millisecond
			}
			t0 := time.Now()
			hits, vinfo, err := docs.FindWith(db, q, limit, docs.VecOpt{Weight: w, Timeout: vecTimeout, OutPerFile: 2})
			lat := int(time.Since(t0).Milliseconds())
			if err != nil {
				return err
			}
			if w <= 0 {
				vinfo = info // 档位关的那条要标 tier，不是 off
			}
			// 记一笔使用日志（mode='doc'）。
			//
			// 为什么 doc find 也要记账：方案 §1.1 的需求表只有 168 条样本，而“文档类需求到底有多少”
			// 是 A 线要不要继续投人的依据 —— 这一路以前**完全没有使用日志**。
			// 失败只忽略：记账不能把检索本身弄挂。
			nbytes := 0
			for _, h := range hits {
				nbytes += len(h.Text)
			}
			_ = db.LogQuery(store.QueryLogRow{
				Mode: "doc", Q: q, ResultN: len(hits), Bytes: nbytes, LatencyMS: lat,
			})
			out := cmd.OutOrStdout()
			if format == "json" {
				// 对象而不是裸数组（A2）：向量路被跳过时必须能看见**为什么**，
				// 否则"跨语言查不到"会变成一个查不出原因的谜。
				return json.NewEncoder(out).Encode(struct {
					docs.VecInfo
					Hits []docs.Hit `json:"hits"`
				}{VecInfo: vinfo, Hits: hits})
			}
			if len(hits) == 0 {
				fmt.Fprintln(out, "没有命中（先 mnemo doc index <dir>；或换个更具体的词）")
				return nil
			}
			for i, h := range hits {
				text := h.Text
				if bytes > 0 && len(text) > bytes {
					text = text[:bytes]
				}
				fmt.Fprintf(out, "%d. %s:%d-%d  [%s %.2f]\n", i+1, h.Rel, h.LineFrom, h.LineTo, h.Lang, h.Score)
				for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
					fmt.Fprintf(out, "   %s\n", line)
				}
			}
			if vinfo.State == "skipped" && vinfo.Why != "off" {
				fmt.Fprintf(cmd.ErrOrStderr(), "（向量路跳过：%s）\n", vinfo.Why)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.IntVar(&limit, "limit", 8, "最多几条")
	f.IntVar(&bytes, "bytes", 600, "每条最多显示多少字节")
	f.StringVar(&format, "format", "text", "输出格式：text|json")
	f.Float64Var(&weight, "w", -1, "向量路权重（0=只用 FTS；-1=按 MNEMO_DOC_VECTOR_W，默认 2.0）")
	f.DurationVar(&vecTimeout, "vec-timeout", 0, "查询向量化超时（默认 MNEMO_DOC_VECTOR_TIMEOUT_MS=300ms）")
	return c
}

// docVectorCmd 文档段的向量层（pro 档）：只剩一个回滚动作。
//
// 建向量走 `mnemo vector build --kind doc`（与磁盘/内存打交道的那套码在 internal/docs），
// stats 也挂在 vector 下 —— 运维习惯是"向量的事找 vector"，而清理是**危险的**那一侧
// （清完 doc find 立刻掉回纯 FTS），所以它跟着 doc 走、一眼看到是文档层的动作。
func docVectorCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "vector",
		Short: "文档段向量层的清理（建向量用 mnemo vector build --kind doc）",
	}
	var dbPath string
	clear := &cobra.Command{
		Use:   "clear",
		Short: "删掉全部文档段向量（回滚：doc find 立刻退回纯 FTS）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			n, err := db.ClearDocVectors()
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已删除 %d 条文档段向量（doc find 退回纯 FTS）\n", n)
			return nil
		},
	}
	clear.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.AddCommand(clear)
	return c
}

func docLsCmd() *cobra.Command {
	var dbPath, root, format string
	var limit int
	c := &cobra.Command{
		Use:   "ls",
		Short: "列出已索引的文件",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			list, err := db.ListDocs(root, limit)
			if err != nil {
				return err
			}
			if format == "json" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(list)
			}
			out := cmd.OutOrStdout()
			if len(list) == 0 {
				fmt.Fprintln(out, "（没有索引任何文档；用 mnemo doc index <dir>）")
				return nil
			}
			for _, d := range list {
				fmt.Fprintf(out, "%s/%s  [%s %d KB, %d 段]\n", d.Root, d.Rel, d.Lang, d.Bytes/1024, d.Chunks)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&root, "root", "", "只看这棵树的")
	c.Flags().IntVar(&limit, "limit", 200, "最多列几条")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func docStatsCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "stats",
		Short: "索引统计",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			s, err := db.DocStats()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if s.Docs == 0 {
				fmt.Fprintln(out, "· 文档层：未索引（mnemo doc index <dir>）")
				return nil
			}
			fmt.Fprintf(out, "文档层：%d 个文件 / %d 段 / %.1f MB\n", s.Docs, s.Chunks, float64(s.Bytes)/(1<<20))
			for _, r := range s.Roots {
				fmt.Fprintf(out, "  %s\n", r)
			}
			if s.UpdatedAt > 0 {
				fmt.Fprintf(out, "最近更新：%s\n", time.UnixMilli(s.UpdatedAt).Format("2006-01-02 15:04"))
			}
			fmt.Fprintln(out, "召回侧默认关闭（MNEMO_PRIOR_DOC=0.3 才参与）")
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

func docRmCmd() *cobra.Command {
	var dbPath string
	var all bool
	c := &cobra.Command{
		Use:   "rm [dir]",
		Short: "摘掉一棵树的索引（--all 摘掉全部）",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if all {
				s, err := db.DocStats()
				if err != nil {
					return err
				}
				total := 0
				for _, r := range s.Roots {
					_, _, err := db.DeleteDocRoot(r)
					if err != nil {
						return err
					}
					total++
				}
				fmt.Fprintf(out, "已摘掉 %d 棵树的索引\n", total)
				return nil
			}
			if len(args) == 0 {
				return fmt.Errorf("要么给一个目录，要么 --all")
			}
			docsN, chunks, err := db.DeleteDocRoot(args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "已摘掉 %s：%d 个文件 / %d 段\n", args[0], docsN, chunks)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&all, "all", false, "摘掉全部文档索引")
	return c
}
