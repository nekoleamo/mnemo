package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/spf13/cobra"
)

// pageCmd 页层：一段过程/一个主题的聚合，成员是会话。
//
// 为什么不是 notes 的别名：note 是一句结论（自带真值），page 是聚合（成员是会话）。
// 召回命中一页时，用户下一步要看的是那几条会话 —— 所以页必须存成员，
// 这是它与"抽取式伪页"（§26 实测零收益）最根本的区别：伪页没有成员，只是一段文本。
func pageCmd() *cobra.Command {
	c := &cobra.Command{Use: "page", Short: "页层：一段过程/主题的聚合（成员是会话）"}
	c.AddCommand(pageAddCmd(), pageLsCmd(), pageShowCmd(), pageRmCmd(), pageEditCmd(), pageBuildCmd(),
		pageReindexCmd(), pageRefreshCmd())
	return c
}

func pageAddCmd() *cobra.Command {
	var question, title, content, keywords, project, folder, source, dbPath string
	var sessions, projectOf string
	var jsonOut bool
	c := &cobra.Command{
		Use:   "add",
		Short: "新建一页（--session 可重复，或用 --sessions 逗号分隔）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			mem := splitCSV(sessions)
			if projectOf != "" {
				// 从某会话反查项目名（省得手填错）
				if p, ok := sessionProject(db, projectOf); ok {
					project = p
				}
			}
			if question == "" {
				question = title // --title 是 --question 的别名（页的身份就是它回答的问题）
			}
			id, err := db.AddPage(store.Page{
				Project: project, Folder: folder, Question: question, ContentMD: content,
				Keywords: keywords, Source: source, Sessions: mem,
				Pinned: source == "manual", // 人写的页默认 pinned：模型不许覆盖
			})
			if err != nil {
				return err
			}
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(map[string]any{"id": id})
			}
			fmt.Printf("#%d\n", id)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&question, "question", "", "页标题（必填，页的身份；簇页是抽取式短语，手写页可写成一句话）")
	f.StringVar(&title, "title", "", "--question 的别名（老手会顺手写 title）")
	f.StringVar(&content, "content", "", "答案正文（Markdown）")
	f.StringVar(&folder, "folder", "/", "目录（默认 /）")
	f.StringVar(&keywords, "keywords", "", "关键词（空格或逗号分隔，用于召回）")
	f.StringVar(&project, "project", "*", "项目名（'*' = 全局）")
	f.StringVar(&source, "source", "manual", "来源：manual|cluster|model")
	f.StringVar(&sessions, "sessions", "", "成员会话 id（逗号分隔）")
	f.StringVar(&projectOf, "project-of", "", "从该会话继承项目名")
	f.BoolVar(&jsonOut, "json", false, "输出 JSON")
	return c
}

func pageLsCmd() *cobra.Command {
	var project, format, dbPath string
	var limit int
	c := &cobra.Command{
		Use:   "ls",
		Short: "列出页",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			pages, err := db.ListPages(project, limit)
			if err != nil {
				return err
			}
			if format == "json" {
				return json.NewEncoder(os.Stdout).Encode(pages)
			}
			if len(pages) == 0 {
				fmt.Fprintln(os.Stderr, "（没有页；用 `mnemo page add` 或 `mnemo page build` 生成）")
				return nil
			}
			for _, p := range pages {
				flag := ""
				if p.Stale {
					flag = " ⚠️stale"
				}
				if p.Pinned {
					flag += " 📌"
				}
				fmt.Printf("#%-3d [%s%s] %s  （%d 会话，rev%d）%s\n", p.ID, p.Project, p.Folder,
					oneLine(p.Question, 56), len(p.Sessions), p.Revision, flag)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&project, "project", "", "只看该项目（含全局 '*'）")
	f.IntVar(&limit, "limit", 100, "最多几条")
	f.StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func pageShowCmd() *cobra.Command {
	var format, dbPath string
	var sessions int
	c := &cobra.Command{
		Use:   "show <id>",
		Short: "看一页的内容与成员会话",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var id int64
			if _, err := fmt.Sscan(args[0], &id); err != nil {
				return fmt.Errorf("页 id 必须是数字：%s", args[0])
			}
			p, err := db.PageByID(id)
			if err != nil {
				return err
			}
			if p == nil {
				return fmt.Errorf("没有 #%d 这一页", id)
			}
			if format == "json" {
				return json.NewEncoder(os.Stdout).Encode(p)
			}
			fmt.Printf("#%d [%s%s] %s\n", p.ID, p.Project, p.Folder, p.Question)
			fmt.Printf("来源=%s rev=%d pinned=%v", p.Source, p.Revision, p.Pinned)
			if p.Model != "" {
				fmt.Printf(" model=%s", p.Model)
			}
			if p.Stale {
				fmt.Printf(" ⚠️stale")
			}
			fmt.Println()
			if p.Keywords != "" {
				fmt.Printf("关键词：%s\n", p.Keywords)
			}
			if p.ContentMD != "" {
				fmt.Printf("\n%s\n", p.ContentMD)
			}
			if len(p.Sessions) > 0 {
				fmt.Printf("\n成员会话（%d）：\n", len(p.Sessions))
				head := p.Sessions
				if sessions > 0 && len(head) > sessions {
					head = head[:sessions]
				}
				for _, sid := range head {
					title, ts := sessionBrief(db, sid)
					fmt.Printf("  %s  %s  %s\n", shortID(sid), ts, oneLine(title, 56))
				}
				if len(head) < len(p.Sessions) {
					fmt.Printf("  … 另 %d 条\n", len(p.Sessions)-len(head))
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	c.Flags().IntVar(&sessions, "sessions", 20, "最多列多少条成员会话")
	return c
}

func pageRmCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "rm <id>",
		Short: "删除一页（成员关系一并删除，不动会话）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var id int64
			if _, err := fmt.Sscan(args[0], &id); err != nil {
				return fmt.Errorf("页 id 必须是数字：%s", args[0])
			}
			ok, err := db.DeletePage(id)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("没有 #%d 这一页", id)
			}
			fmt.Printf("已删除 #%d\n", id)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

func pageEditCmd() *cobra.Command {
	var question, content, keywords, sessions, dbPath string
	c := &cobra.Command{
		Use:   "edit <id>",
		Short: "改一页（只改传了的字段）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var id int64
			if _, err := fmt.Sscan(args[0], &id); err != nil {
				return fmt.Errorf("页 id 必须是数字：%s", args[0])
			}
			var mem []string
			if cmd.Flags().Changed("sessions") {
				mem = splitCSV(sessions)
				if mem == nil {
					mem = []string{} // 显式传空串 = 清空成员
				}
			}
			ok, err := db.UpdatePage(id, store.PagePatch{
				Question: question, ContentMD: content, Keywords: keywords, Sessions: mem,
			})
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("没有 #%d 这一页", id)
			}
			fmt.Printf("已更新 #%d\n", id)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&question, "question", "", "新的标题（页的身份）")
	f.StringVar(&content, "content", "", "新的答案正文")
	f.StringVar(&keywords, "keywords", "", "新关键词")
	f.StringVar(&sessions, "sessions", "", "新成员（逗号分隔；传空串=清空）")
	return c
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func sessionProject(db *store.DB, sid string) (string, bool) {
	rows, err := db.R().Query(`SELECT project FROM sessions WHERE id = ? OR id LIKE ? LIMIT 1`, sid, sid+"%")
	if err != nil {
		return "", false
	}
	defer rows.Close()
	if rows.Next() {
		var p string
		if err := rows.Scan(&p); err == nil {
			return p, true
		}
	}
	return "", false
}

func sessionBrief(db *store.DB, sid string) (string, string) {
	rows, err := db.R().Query(`SELECT COALESCE(title,''), COALESCE(started_at,0) FROM sessions WHERE id = ? OR id LIKE ? LIMIT 1`, sid, sid+"%")
	if err != nil {
		return "", ""
	}
	defer rows.Close()
	if rows.Next() {
		var t string
		var ts int64
		if err := rows.Scan(&t, &ts); err == nil {
			if ts > 0 {
				return t, time.UnixMilli(ts).Format("2006-01-02")
			}
			return t, ""
		}
	}
	return "", ""
}

func shortID(sid string) string {
	if len(sid) > 8 {
		return sid[:8]
	}
	return sid
}

func pageReindexCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "reindex",
		Short: "重算所有页的 text_bigram（改过归一化规则后跑一次）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			n, err := db.ReindexPages()
			if err != nil {
				return err
			}
			fmt.Printf("重算 %d 页的 bigram\n", n)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

// pageRefreshCmd 页的自动更新：给人工页打过期标记、把派生页整批重算。
//
// 为什么两类页处理方式不同（这条是设计决定，不是偷懒）：
//   - 人工/模型页（pinned）：**只标记 stale，绝不自动改写**。pinned 的语义是"人定过"，
//     自动重写会让人不敢再改页（"我改完它下次又变回去"），那比"内容稍旧"更糟。
//   - 派生页（source=cluster）：整批重算。它们的正文本来就是机器从会话里抽的，
//     逐页 diff 反而会得到"新旧页混在一起、内容互相矛盾"（聚类是全局的）。
func pageRefreshCmd() *cobra.Command {
	var dbPath string
	var dry, rebuild bool
	var minSize, maxPages int
	c := &cobra.Command{
		Use:   "refresh",
		Short: "页的自动更新：人工页打过期标记 + 派生页整批重算（零模型）",
		Long: `两种页两种处置：

  人工/模型页（pinned）  只根据"成员会话在页更新之后又长了新内容"打 stale 标记，
                         **不自动改写**（人定过的东西不该被机器覆盖）
  派生页（cluster）      整批重算（删旧建新）—— 聚类是全局的，逐页 diff 会得到互相矛盾的页

默认两步都做；--mark-only 只打标记；--rebuild-only 只重算派生页。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			// 1) 新鲜度
			st, err := db.PageStaleness()
			if err != nil {
				return err
			}
			marked, cleared := 0, 0
			for _, s := range st {
				want := s.NewEvents > 0
				if want == s.Stale {
					continue
				}
				if s.Source == "cluster" {
					continue // 派生页靠重建，不靠标记
				}
				if dry {
					if want {
						marked++
					} else {
						cleared++
					}
					continue
				}
				if err := db.SetPageStale(s.PageID, want); err != nil {
					return err
				}
				if want {
					marked++
				} else {
					cleared++
				}
			}
			fmt.Fprintf(out, "新鲜度：新标过期 %d 页、清除标记 %d 页（共检查 %d 页）\n", marked, cleared, len(st))
			for _, s := range st {
				if s.NewEvents > 0 && s.Source != "cluster" {
					fmt.Fprintf(out, "  #%d %s：页更新后有 %d 条新事件（最新 %s）\n",
						s.PageID, map[bool]string{true: "pinned", false: "人工"}[s.Pinned], s.NewEvents,
						time.UnixMilli(s.NewestEvent).Format("2006-01-02"))
				}
			}

			if rebuild && !dry {
				// 2) 派生页整批重算（复用 build 的聚类 + 抽取式写页）
				cl, err := retrieve.ClusterSessions(db, retrieve.ClusterOpt{MinSize: minSize, MaxPages: maxPages})
				if err != nil {
					return err
				}
				var pages []store.Page
				for _, c := range cl {
					cp := clusterForPage{Title: c.Title, Keywords: c.Keywords, Project: c.Project, Sessions: c.Sessions}
					q, content, kw := extractivePage(db, cp)
					pages = append(pages, store.Page{
						Project: c.Project, Question: q, ContentMD: content, Keywords: kw,
						Source: "cluster", Sessions: c.Sessions,
					})
				}
				added, updated, removed, err := db.UpsertClusterPages(pages)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "派生页：新增 %d、更新 %d（id 不变）、删除 %d\n", added, updated, removed)
				if len(pages) == 0 {
					fmt.Fprintln(out, "  （没有可重建的簇：会话太少，或标题差异太大 —— 聚类规则见 internal/retrieve/cluster.go）")
				}
			}
			if dry {
				fmt.Fprintln(out, "（--dry：未写入）")
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.BoolVar(&dry, "dry", false, "只看会改什么")
	f.BoolVar(&rebuild, "rebuild", true, "重算派生页（--rebuild=false 只打标记）")
	f.IntVar(&minSize, "min-size", 4, "聚类：一簇至少几个会话")
	f.IntVar(&maxPages, "max-pages", 20, "聚类：最多派生几页")
	return c
}

// pageBuildCmd 零模型聚类派生页（B2）。详见 internal/cluster。
func pageBuildCmd() *cobra.Command {
	var minSize, maxPages, maxSessions int
	var project, source, dbPath, writer, exportPath, importPath, fromPath string
	var dry bool
	c := &cobra.Command{
		Use:   "build",
		Short: "用会话向量聚类派生页（零模型；source=cluster）",
		Long: `把最近的会话按 LSA 向量做"领袖聚类"（greedy leader clustering），
每个簇生成一页：标题取簇内最高频的主题词，摘要取簇内代表会话的提纲，成员是簇内会话。

零模型：只用已经在库里的 LSA 派生层，不调任何 embedding 服务。

写页方式（--writer）：
  extractive  （默认）零模型抽取：问题来自簇内合成问，正文来自笔记 + 提纲 + 路径计数
  raw         只存聚类标题（最省，质量也最差，用于观察聚类本身）
  llm         模型写“为什么”。**两段式**（mnemo 自己不发模型请求）：
                mnemo page build --writer llm --export /tmp/pages.jsonl
                → llm_cmd 批处理 → mnemo page build --writer llm --import /tmp/pages.out.jsonl
              正文没引用任何成员会话 id 的、超长的、人工/pinned 页 —— 一律不改，退回抽取式。
              source 仍是 cluster，所以对召回排名零影响（聚类页在召回里被硬性跳过）。
              实测 20 簇 = 73.5k 字符输入、0.0939 元、单页 p50 32 s（离线一次，运行时零花费）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if writer == "llm" {
				// 模型写页属于 pro 能力（见 internal/tier）：base 档直接拒绝，
				// 而不是悄悄退化成 raw（那样人以为写了"为什么"，其实什么都没写）。
				if err := requireTierFor(db, "page-llm"); err != nil {
					return err
				}
				if importPath != "" {
					// 回写不用重聚类：按页 id 改，只改 source=cluster 且未 pinned 的
					_, _, err := importPageLLM(db, importPath, fromPath, cmd.OutOrStdout())
					return err
				}
				if exportPath == "" {
					return fmt.Errorf("--writer llm 是两段式：先 `--export /tmp/pages.jsonl`（写抽取式正文 + 导出素材），\n" +
						"批处理跑完再 `--import /tmp/pages.out.jsonl --from /tmp/pages.jsonl` 回写。\n" +
						"注意：page build / maintain 重建派生页会把正文换回抽取式，重建后需重跑一遍。")
				}
			}
			cl, err := retrieve.ClusterSessions(db, retrieve.ClusterOpt{
				MinSize: minSize, MaxPages: maxPages, MaxSessions: maxSessions,
			})
			if err != nil {
				return err
			}
			if dry || len(cl) == 0 {
				for _, c := range cl {
					fmt.Printf("[%s] %s  （%d 会话）\n", c.Project, c.Title, len(c.Sessions))
				}
				if len(cl) == 0 {
					fmt.Fprintln(os.Stderr, "（没有可聚类的会话向量；先跑 `mnemo index --rebuild-derived`）")
				}
				return nil
			}
			var pages []store.Page
			var entries []pageEntry
			for _, c := range cl {
				page := store.Page{
					Project: c.Project, Question: c.Title, ContentMD: c.Summary,
					Keywords: c.Keywords, Source: source, Sessions: c.Sessions,
				}
				if writer != "raw" {
					// 零模型：问题来自簇内合成问，正文来自笔记 + 提纲 + 路径计数。
					// --writer llm 也先写这一份：模型失败/没守模板的页就靠它兜底
					cq := clusterForPage{Title: c.Title, Keywords: c.Keywords, Project: c.Project, Sessions: c.Sessions}
					page.Question, page.ContentMD, page.Keywords = extractivePage(db, cq)
					page.Source = "cluster"
				}
				pages = append(pages, page)
				// id 等写库后再对；Question 记最终写进库的那个
				entries = append(entries, pageEntry{Question: page.Question, Cluster: c})
			}
			// 走增量 upsert（成员重叠 ≥50% 复用旧页 id）而不是 AddPage：
			// 以前每次 build 都新增一批页 —— 实测连跑两次 20 → 25 → 30，页只增不减。
			added, updated, removed, err := db.UpsertClusterPages(pages)
			if err != nil {
				return err
			}
			fmt.Printf("派生页 +%d / ~%d / -%d → %s\n", added, updated, removed, filepath.Base(dbPath))
			if writer == "llm" {
				// 页 id 在 upsert 之后才有：按 项目+问题 对回去，只导出真的落库了的页
				idx := clusterPageIndex(db)
				var ready []pageEntry
				for _, e := range entries {
					if id, ok := idx[e.Cluster.Project+"\x00"+e.Question]; ok {
						e.ID = id
						ready = append(ready, e)
					}
				}
				return exportPageLLM(db, ready, exportPath, cmd.OutOrStdout())
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.IntVar(&minSize, "min-size", 3, "一个簇至少几个会话")
	f.IntVar(&maxPages, "max-pages", 24, "最多派生几页")
	f.IntVar(&maxSessions, "max-sessions", 1200, "最多看多少个会话")
	f.StringVar(&project, "project", "", "只聚该项目（空=全部）")
	f.StringVar(&source, "source", "cluster", "写入的 source")
	f.StringVar(&writer, "writer", "extractive", "写页方式：extractive（零模型，默认）|raw（只存聚类标题）|llm（两段式模型写，pro 档）")
	f.StringVar(&exportPath, "export", "", "（--writer llm）导出每页素材到 JSONL，交给 llm_cmd")
	f.StringVar(&importPath, "import", "", "（--writer llm）回写模型写的正文；缺引用/超长的页退回抽取式")
	f.StringVar(&fromPath, "from", "", "（--writer llm --import）导出文件；批处理输出是 {\"i\":序号} 时按它映射页 id")
	f.BoolVar(&dry, "dry", false, "只打印，不写库")
	_ = project
	return c
}
