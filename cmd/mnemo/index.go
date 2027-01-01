package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/adapters/sources"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
	"github.com/nekoleamo/mnemo/internal/vector"
)

func indexCmd() *cobra.Command {
	var (
		source  string
		root    string
		dbPath  string
		verbose bool
		inline  int
		reread  bool
	)
	c := &cobra.Command{
		Use:   "index",
		Short: fmt.Sprintf("增量索引会话（内置 %s，可扩展）", strings.Join(sources.IDs(), " / ")),
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, ok := sources.Get(source)
			if !ok {
				return fmt.Errorf("暂不支持的源: %s（可用 %s；或往 %s 放一份 yaml）",
					source, strings.Join(sources.IDs(), " / "), sources.Dir())
			}
			if root == "" {
				root = spec.RootDir()
				if root == "" {
					return fmt.Errorf("--root 必填（源 %s 没有默认路径）", source)
				}
			}
			if inline > 0 {
				store.InlineMax = inline
			}
			// 索引是一次性 CLI：堆上限与小页缓存一起压峰值 RSS（常驻路径仍用 96MB / 32MB）。
			debug.SetMemoryLimit(64 << 20)
			store.WriteCacheKB = 8192
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			srcID := source
			if err := db.UpsertSource(store.Source{ID: srcID, Kind: "jsonl", Root: root}); err != nil {
				return err
			}

			start := time.Now()
			st, err := runIndexSource(db, srcID, root)
			if err != nil {
				return err
			}
			elapsed := time.Since(start)

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "源=%s 根=%s\n", srcID, root)
			fmt.Fprintf(out, "文件 %d（跳过 %d）  新增会话 %d  新增事件 %d  读取 %.1f MB\n",
				st.Files, st.Skipped, st.Sessions, st.Events, float64(st.BytesRead)/(1<<20))
			if st.Pruned > 0 {
				fmt.Fprintf(out, "游标清理 %d 条已不存在的文件（只清游标，库里的事件保留）\n", st.Pruned)
			}
			if st.BadLines > 0 {
				fmt.Fprintf(out, "坏行 %d（已跳过）\n", st.BadLines)
			}
			// 坏文件（损坏/截断/解压超限/stat 失败等）：以前被 runStats 丢掉，坏文件从此静默
			// 消失（游标不动 → 每轮重试却永远没人知道）。必须有生产出口：计数 + 逐条路径原因。
			if st.BadFiles > 0 {
				fmt.Fprintf(out, "坏文件 %d（已跳过，游标不动，下一轮会重试）\n", st.BadFiles)
				for _, p := range st.BadPaths {
					fmt.Fprintf(out, "  %s\n", p)
				}
			}
			fmt.Fprintf(out, "耗时 %s（%.0f ms）\n", elapsed.Round(time.Millisecond), float64(elapsed.Microseconds())/1000)
			// 派生层自动刷新（opt-in）：LSA / 向量 / 模板问都是快照，不刷新就会悄悄变旧。
			// 默认关——三个层各有代价（LSA 8s+42MB、向量 34s+需服务在线），不该让一次普通索引变慢。
			if st.Events > 0 && refreshDerived() {
				refreshDerivedLayers(cmd, db)
			}
			// 重读头行：schema 加了派生列（如 v22 的 parent_id）之后，存量文件 offset==size
			// 永远不会被重读，必须显式跑一次（2026-12-07 审查 high）。幂等、不碰事件与游标。
			if reread {
				start := time.Now()
				hs, err := (sources.Adapter{Spec: spec, Root: root}).RefreshHeaders(db)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "重读头行：文件 %d，带父边 %d 条已回写（%s）\n",
					hs.Files, hs.WithParent, time.Since(start).Round(time.Millisecond))
			}
			if verbose {
				var ev, blobs, sess int
				_ = db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&ev)
				_ = db.R().QueryRow(`SELECT COUNT(*) FROM event_blobs`).Scan(&blobs)
				_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sess)
				fmt.Fprintf(out, "库内：sessions=%d events=%d blobs=%d\n", sess, ev, blobs)
			}
			return nil
		},
	}
	c.Flags().StringVar(&source, "source", "pi", fmt.Sprintf("采集源（内置 %s，可扩展）", strings.Join(sources.IDs(), " / ")))
	c.Flags().StringVar(&root, "root", "", "会话根目录（默认取该源声明里的路径）")
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVarP(&verbose, "verbose", "v", false, "打印库内条数")
	c.Flags().IntVar(&inline, "inline-max", store.InlineMax, "events.text 内联字节上限（进 FTS 的部分）")
	c.Flags().BoolVar(&reread, "reread-headers", false, "重读已索引文件的头行，回写后来才加的派生列（如 v22 的 parent_id）；幂等")
	return c
}

// runIndexSource 跑一个采集源的增量索引（index 与 maintain 共用）。
//
// 抽出来的理由：`mnemo index` 是手动入口，`mnemo maintain` 是自动保鲜入口，
// 两者必须走**同一条代码路径** —— 否则"手动跑完是好的、自动跑完数据不对"这类问题永远测不出来。
func runIndexSource(db *store.DB, srcID, root string) (runStats, error) {
	spec, ok := sources.Get(srcID)
	if !ok {
		return runStats{}, fmt.Errorf("暂不支持的源: %s（可用 %s）", srcID, strings.Join(sources.IDs(), " / "))
	}
	raw, err := db.LoadCursor(srcID)
	if err != nil {
		return runStats{}, err
	}
	var cur sources.Cursor
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &cur)
	}
	s, err := (sources.Adapter{Spec: spec, Root: root}).Index(db, &cur)
	if err != nil {
		_ = db.FailCursor(srcID, err)
		return runStats{}, err
	}
	st := runStats{Files: s.Files, Pruned: s.Pruned, Skipped: s.Skipped, Sessions: s.Sessions,
		Events: s.Events, BytesRead: s.BytesRead, BadLines: s.BadLines,
		BadFiles: s.BadFiles, BadPaths: s.BadPaths}
	blob, err := json.Marshal(cur)
	if err != nil {
		return st, err
	}
	if err := db.SaveCursor(srcID, string(blob)); err != nil {
		return st, err
	}
	return st, nil
}

// refreshDerived 是否在索引后刷新派生层（MNEMO_REFRESH_DERIVED=1 或 on/true/yes）。
func refreshDerived() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MNEMO_REFRESH_DERIVED"))) {
	case "1", "on", "true", "yes":
		return true
	}
	return false
}

// refreshDerivedLayers 刷新模板问 +（服务在线时）会话向量。
//
// LSA 刻意不自动跑：8 秒、+42 MB、且实测只有 +3 条 hit@1，不值得每次索引都动它；
// 它的模型过期更慢（会话级词分布变化慢），手动或按周跑一次就够（doctor 会提醒）。
// refreshLimit 一次自动刷新最多补多少个会话：向量是 20~40 ms/段，30 个会话约 20~30 秒，
// 超过这个量就只提示用户手动跑 `mnemo vector build`（index 本身应该是秒级的）。
const refreshLimit = 30

func refreshDerivedLayers(cmd *cobra.Command, db *store.DB) {
	out := cmd.OutOrStdout()
	t0 := time.Now()
	tr, err := buildTemplateQueries(db, templateMaxQ, 100000, false, out)
	if err != nil {
		fmt.Fprintf(out, "派生层：模板问刷新失败（%v），已跳过\n", err)
	} else {
		fmt.Fprintf(out, "派生层：模板问 %d 条 / 覆盖 %d 会话（%s）\n", tr.Added, tr.Sessions, tr.Elapsed.Round(time.Millisecond))
	}

	// 标题伪文档（v9）：纯 SQL、几百行、毫秒级，**不调模型**，所以放在档位闸门之前。
	// 增量判据只看条数：会话数变了就重建（标题几乎不变，重建成本可忽略）。
	if with, total, err := db.TitleCoverage(); err == nil && with != total {
		if n, err := db.RebuildSessionTitles(); err != nil {
			fmt.Fprintf(out, "派生层：标题伪文档刷新失败（%v），已跳过\n", err)
		} else {
			fmt.Fprintf(out, "派生层：标题伪文档 %d/%d 个会话（新增/更新 %d）\n", n, total, n-with)
		}
	}

	// 档位闸门：**base 档连 Ping 都不发**。base 的承诺是"召回全程不调模型"，
	// 而一次连接尝试就已经是"碰了模型服务"（本地服务还会被唤起、占端口、耗电）。
	// 这条以前漏了：index 不看档位就 Ping embedding 服务，等于 base 档也在用模型。
	if !tier.Usable(db, "vector-build") {
		// 先看是不是被总开关关掉：那种情况切 pro 也不生效，不能归因 base 档（2026-12-30 审查）。
		if reason := tier.KillReason("vector-build"); reason != "" {
			fmt.Fprintf(out, "派生层：向量刷新未启用：%s\n", reason)
		} else {
			fmt.Fprintln(out, "派生层：向量刷新属于 pro 档能力（base 不调任何模型），已跳过")
		}
		return
	}
	embCfg := retrieve.ResolveEmbed(db)
	if !embCfg.Configured() {
		fmt.Fprintln(out, "派生层：pro 档还没配 embedding 目标（embed_url / embed_model），跳过向量刷新")
		return
	}
	client := vector.New(embCfg.URL, embCfg.Model, 120*time.Second).WithKey(embCfg.Key)
	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Minute)
	defer cancel()
	if err := client.Ping(ctx); err != nil {
		fmt.Fprintf(out, "派生层：embedding 服务不可用（%v），跳过向量刷新\n", err)
		return
	}
	// 增量：只补"没有向量 / 模型变了 / 会话还在长"的那几个，别每次全量重建 4 分钟。
	need, err := db.SessionsNeedingVectors(client.Model(), refreshLimit)
	if err != nil {
		fmt.Fprintf(out, "派生层：向量刷新失败（%v）\n", err)
		return
	}
	if len(need) == 0 {
		fmt.Fprintln(out, "派生层：会话向量已是最新，跳过")
		return
	}
	vr, err := buildSessionVectors(ctx, db, client, 16, 4, refreshLimit, need, out)
	if err != nil {
		fmt.Fprintf(out, "派生层：向量刷新失败（%v）\n", err)
		return
	}
	fmt.Fprintf(out, "派生层：会话向量 增量 %d/%d 个会话 / %d 维（%s，累计 %s）\n",
		vr.Kept, len(need), vr.Dim, vr.Elapsed.Round(time.Second), time.Since(t0).Round(time.Second))
	fmt.Fprintln(out, "提示：LSA 不自动刷新（8s/+42MB 不值得），需要时跑 mnemo lsa build")
}

// runStats 两个适配器共用的统计口径（字段顺序一致）。
type runStats struct {
	Files     int
	Pruned    int
	Skipped   int
	Sessions  int
	Events    int
	BytesRead int64
	BadLines  int
	// BadFiles / BadPaths 必须原样带出去：适配器侧统计了却在 runStats 丢掉，
	// 坏文件就没有任何生产出口（badfile-signal-dropped / silent-error-swallow）。
	BadFiles int
	BadPaths []string
}
