package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// syncCmd 跨机器同步：**只搬"记忆的结论层"，不搬原始语料**。
//
// 这条边界是产品决定（见 internal/store/sync.go 的注释）：
//   - notes / pages / session_queries 重造代价最高（结论要人重新想、合成问要重新花模型钱）
//   - events/sessions 原始 transcript 几百 MB，而且它本来就在自己那台机器上
//
// 所以两条硬约束必须让用户看见：
//  1. 导入后**召回不会全**（那台机器的会话事件不在这儿）—— 命令输出里明说；
//  2. 导入是**只增不删**（同步不该成为远程删除的工具）。
func syncCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "sync",
		Short: "跨机器同步：搬笔记/页/合成问（不搬原始 transcript）",
		Long: `跨机器同步记忆的"结论层"。

同步什么：笔记、页（含成员会话 id）、合成问。
不同步什么：会话与事件（原始 transcript 几百 MB，且它本来就在自己那台机器上）。

因此导入之后，**页/笔记能命中，但那台机器的会话事件不在本地** —— 需要原始上下文时，
要么在那台机器上查，要么用 ingest 把会话灌进来。`,
	}
	c.AddCommand(syncExportCmd(), syncImportCmd(), syncStatusCmd())
	return c
}

func syncExportCmd() *cobra.Command {
	var dbPath, outPath, since string
	var kinds string
	c := &cobra.Command{
		Use:   "export",
		Short: "导出可同步的记录（NDJSON）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			cut, err := parseSince(since)
			if err != nil {
				return err
			}
			want := map[string]bool{"note": true, "page": true, "query": true}
			if k := strings.TrimSpace(kinds); k != "" {
				want = map[string]bool{}
				for _, part := range strings.Split(k, ",") {
					want[strings.TrimSpace(part)] = true
				}
			}
			out := cmd.OutOrStdout()
			if outPath != "" && outPath != "-" {
				if dir := filepath.Dir(outPath); dir != "" && dir != "." {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						return err
					}
				}
				f, err := os.Create(outPath)
				if err != nil {
					return err
				}
				defer f.Close()
				out = f
			}
			bw := bufio.NewWriter(out)
			defer bw.Flush()
			enc := json.NewEncoder(bw)
			origin := db.SyncOrigin()
			var nNote, nPage, nQuery int
			emit := func(it store.SyncItem) error {
				it.Origin, it.Version = origin, 1
				return enc.Encode(it)
			}
			if want["note"] {
				notes, err := db.NotesForSync(cut)
				if err != nil {
					return err
				}
				for i := range notes {
					if err := emit(store.SyncItem{Kind: "note", Note: &notes[i]}); err != nil {
						return err
					}
					nNote++
				}
			}
			if want["page"] {
				pages, err := db.PagesForSync(cut)
				if err != nil {
					return err
				}
				for i := range pages {
					if err := emit(store.SyncItem{Kind: "page", Page: &pages[i]}); err != nil {
						return err
					}
					nPage++
				}
			}
			if want["query"] {
				qs, err := db.QueriesForSync(cut)
				if err != nil {
					return err
				}
				for i := range qs {
					if err := emit(store.SyncItem{Kind: "query", Query: &qs[i]}); err != nil {
						return err
					}
					nQuery++
				}
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "导出：笔记 %d、页 %d、合成问 %d（origin=%s）\n", nNote, nPage, nQuery, origin)
			if outPath != "" && outPath != "-" {
				if st, err := os.Stat(outPath); err == nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "→ %s（%.1f KB）\n", outPath, float64(st.Size())/1024)
				}
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVarP(&outPath, "out", "o", "-", "输出文件（默认 stdout）")
	f.StringVar(&since, "since", "", "只导更新时间晚于该时刻（2006-01-02 或 RFC3339）")
	f.StringVar(&kinds, "kinds", "", "只导这几类（note,page,query 逗号分隔；默认全导）")
	return c
}

func syncImportCmd() *cobra.Command {
	var dbPath, inPath string
	var dry bool
	c := &cobra.Command{
		Use:   "import",
		Short: "导入同步记录（只增不删；按内容去重）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			in := os.Stdin
			if inPath != "" && inPath != "-" {
				f, err := os.Open(inPath)
				if err != nil {
					return err
				}
				defer f.Close()
				in = f
			}
			var nNoteNew, nNoteDup, nPageNew, nPageUpd, nPageSame int
			var nQueryNew, nQueryDup, nQueryNoSession int
			origins := map[string]int{}
			sc := bufio.NewScanner(in)
			sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
			line := 0
			for sc.Scan() {
				line++
				raw := strings.TrimSpace(sc.Text())
				if raw == "" || strings.HasPrefix(raw, "#") {
					continue
				}
				var it store.SyncItem
				if err := json.Unmarshal([]byte(raw), &it); err != nil {
					return fmt.Errorf("第 %d 行不是合法 NDJSON：%w", line, err)
				}
				if it.Origin != "" {
					origins[it.Origin]++
				}
				switch it.Kind {
				case "note":
					if it.Note == nil {
						continue
					}
					exists, err := db.NoteExistsByText(it.Note.Project, it.Note.Text)
					if err != nil {
						return err
					}
					if exists {
						nNoteDup++
						continue
					}
					if dry {
						nNoteNew++
						continue
					}
					n := *it.Note
					n.ID = 0
					n.Pinned = false // 别人的"钉住"不该钉住我的库
					if _, err := db.AddNote(n); err != nil {
						return fmt.Errorf("第 %d 行导入笔记失败：%w", line, err)
					}
					nNoteNew++
				case "page":
					if it.Page == nil {
						continue
					}
					p := *it.Page
					p.ID = 0
					cur, err := db.PageBySlug(p.Project, p.Folder, p.Slug)
					if err != nil {
						return err
					}
					if cur == nil {
						if dry {
							nPageNew++
							continue
						}
						p.Pinned = false
						if _, err := db.AddPage(p); err != nil {
							return fmt.Errorf("第 %d 行导入页失败：%w", line, err)
						}
						nPageNew++
						continue
					}
					if p.Revision <= cur.Revision {
						nPageSame++
						continue
					}
					if dry {
						nPageUpd++
						continue
					}
					// 那边的版本更新：以它为准，但**本地 pinned 的页不被覆盖**
					// （pinned 的语义就是"人定过，模型/对端不许改"）
					if cur.Pinned {
						nPageSame++
						continue
					}
					if _, err := db.UpdatePage(cur.ID, store.PagePatch{
						Question: p.Question, ContentMD: p.ContentMD, Keywords: p.Keywords,
						Sessions: p.Sessions, Author: "sync:" + it.Origin,
					}); err != nil {
						return err
					}
					nPageUpd++
				case "query":
					if it.Query == nil {
						continue
					}
					q := *it.Query
					if q.QNorm == "" {
						q.QNorm = store.NormalizeForSync(q.Q)
					}
					if q.CreatedAt == 0 {
						q.CreatedAt = time.Now().UnixMilli()
					}
					if dry {
						nQueryNew++
						continue
					}
					res, err := db.ImportQuery(q)
					if err != nil {
						return err
					}
					switch res {
					case store.ImportNew:
						nQueryNew++
					case store.ImportDup:
						nQueryDup++
					case store.ImportNoSession:
						nQueryNoSession++
					}
				default:
					return fmt.Errorf("第 %d 行的 kind=%q 不认识（只支持 note/page/query）", line, it.Kind)
				}
			}
			if err := sc.Err(); err != nil {
				return err
			}
			prefix := ""
			if dry {
				prefix = "（dry-run，未写入）"
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "%s导入完成：\n", prefix)
			fmt.Fprintf(w, "  笔记：新增 %d、已存在跳过 %d\n", nNoteNew, nNoteDup)
			fmt.Fprintf(w, "  页：新增 %d、更新 %d、无需更新 %d\n", nPageNew, nPageUpd, nPageSame)
			fmt.Fprintf(w, "  合成问：新增 %d、已存在 %d、会话不在本地 %d\n", nQueryNew, nQueryDup, nQueryNoSession)
			if len(origins) > 0 {
				var parts []string
				for k, v := range origins {
					parts = append(parts, fmt.Sprintf("%s=%d", k, v))
				}
				fmt.Fprintf(w, "  来源：%s\n", strings.Join(parts, " "))
			}
			if !dry {
				_ = db.MarkSynced(time.Now().UnixMilli())
			}
			if nQueryNoSession > 0 {
				fmt.Fprintln(w, "提示：合成问依附于会话，本机没有那个会话时会被跳过 ——")
				fmt.Fprintln(w, "      同步不含原始 transcript，需要那台机器的会话请用 `mnemo ingest` 灌进来。")
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVarP(&inPath, "in", "i", "-", "输入文件（默认 stdin）")
	f.BoolVar(&dry, "dry", false, "只统计，不写入")
	return c
}

func syncStatusCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "status",
		Short: "看本机可同步的量与最近一次同步时间",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			s, err := db.SyncStats()
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "本机：%s\n", db.SyncOrigin())
			fmt.Fprintf(w, "可同步：笔记 %d、页 %d、合成问 %d\n", s.Notes, s.Pages, s.Queries)
			fmt.Fprintf(w, "不同步：会话 %d、事件 %d（原始语料留在本机）\n", s.Sessions, s.Events)
			if s.LastSync > 0 {
				fmt.Fprintf(w, "最近一次导入：%s\n", time.UnixMilli(s.LastSync).Format("2006-01-02 15:04"))
			} else {
				fmt.Fprintln(w, "最近一次导入：无")
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}
