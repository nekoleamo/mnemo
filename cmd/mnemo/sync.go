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
//   - notes / facts / pages / session_queries 重造代价最高（结论要人重新想、事实要重新花模型钱、
//     合成问要重新生成）
//   - events/sessions 原始 transcript 几百 MB，而且它本来就在自己那台机器上
//   - cards 搬不了：`cards.session_id` 外键指向本机 sessions，跨机的会话 id 不会重合
//
// 所以两条硬约束必须让用户看见：
//  1. 导入后**召回不会全**（那台机器的会话事件不在这儿）—— 命令输出里明说；
//  2. 导入是**只增不删**，且 **"复活"一律不接**（同步不该成为远程删除/远程翻案的渠道）。
func syncCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "sync",
		Short: "跨机器同步：搬笔记/事实/页/合成问（不搬原始 transcript）",
		Long: `跨机器同步记忆的"结论层"。

同步什么：笔记（notes）、事实（facts）、页（含成员会话 id）、合成问（session_queries）。
不同步什么：会话与事件（原始 transcript 几百 MB，且它本来就在自己那台机器上）；
会话卡（cards）也搬不了 —— 它的 session_id 是外键指向本机会话。

合并口径（**不静默覆盖**）：
  · 笔记：按 (project, kind, 正文) 认领；对端 updated_at 更新则改状态/标签，
    但本机 pinned（人编辑过）的不接受；pinned 只增不减。
  · 事实：按 (project, subject, claim) 认领；只接受"否定"方向（active → superseded/invalid），
    反向"复活"不接（记一条冲突，等人裁决）。来源会话不在本机的，session_id 置空而不是丢弃。
  · 墓碑（kind=tombstone）：记下被删笔记的认领键（project/kind/正文 hash，**不带正文**）；
    后续同认领键的笔记项不新增、不复活。默认只记墓碑不删本地笔记，
    import --apply-tombstones 才把外部墓碑传播成删除。

因此导入之后，**页/笔记/事实能命中，但那台机器的会话事件不在本地** —— 需要原始上下文时，
要么在那台机器上查，要么用 ingest 把会话灌进来。`,
	}
	c.AddCommand(syncExportCmd(), syncImportCmd(), syncStatusCmd())
	return c
}

func syncExportCmd() *cobra.Command {
	var dbPath, outPath, since string
	var kinds string
	c := &cobra.Command{
		Use:   "export [文件]",
		Short: "导出可同步的记录（NDJSON；默认 stdout）",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// 位置参数当输出路径：`docs/教程.md` 里一直写的是 `mnemo sync export /tmp/x.json`，
			// 而它以前只认 `-o`、位置参数被**静默忽略**（于是写进 stdout，用户以为落盘了）。
			if len(args) == 1 {
				if outPath != "-" && outPath != args[0] {
					return fmt.Errorf("给了位置参数 %q 又给了 --out %q，只留一个", args[0], outPath)
				}
				outPath = args[0]
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			cut, err := parseSince(since)
			if err != nil {
				return err
			}
			want := map[string]bool{"note": true, "fact": true, "page": true, "query": true, "tombstone": true}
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
			var nNote, nFact, nPage, nQuery, nRel, nTomb int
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
					// 本机自增 id / superseded_by 一律不导出：它们在对端指向**另一条**记录，
					// 带出去只会让人以为"这条笔记在对面被 #37 取代了"。状态已经由 state 表达。
					n := notes[i]
					n.ID, n.SupersededBy = 0, 0
					if err := emit(store.SyncItem{Kind: "note", Note: &n}); err != nil {
						return err
					}
					nNote++
				}
				// 声明边跟着笔记一起搬（没有笔记，边就无从认领）
				rels, err := db.NoteRelsForSync()
				if err != nil {
					return err
				}
				for i := range rels {
					r := rels[i]
					if err := emit(store.SyncItem{Kind: "note_rel", Rel: &r}); err != nil {
						return err
					}
					nRel++
				}
			}
			if want["fact"] {
				facts, err := db.FactsForSync(cut)
				if err != nil {
					return err
				}
				for i := range facts {
					f := facts[i]
					f.ID, f.SupersededBy = 0, 0 // 同上：本机自增编号没有跨机含义
					if err := emit(store.SyncItem{Kind: "fact", Fact: &f}); err != nil {
						return err
					}
					nFact++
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
			if want["tombstone"] {
				ts, err := db.TombstonesForSync(cut)
				if err != nil {
					return err
				}
				for i := range ts {
					if err := emit(store.SyncItem{Kind: "tombstone", Tombstone: &ts[i]}); err != nil {
						return err
					}
					nTomb++
				}
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "导出：笔记 %d、声明边 %d、事实 %d、页 %d、合成问 %d、墓碑 %d（origin=%s）\n",
				nNote, nRel, nFact, nPage, nQuery, nTomb, origin)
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
	f.StringVarP(&outPath, "out", "o", "-", "输出文件（默认 stdout；也可以当位置参数给）")
	f.StringVar(&since, "since", "", "只导更新时间晚于该时刻（2006-01-02 或 RFC3339）")
	f.StringVar(&kinds, "kinds", "", "只导这几类（note,fact,page,query,tombstone 逗号分隔；默认全导）")
	return c
}

// noteSyncHash 同步认领的「内容 hash」（P5 ④ 第二判据）：正文 + 状态 + 标签。
//
// 为什么不用 updated_at 单判：跨机时钟漂移时「对端时间戳更大」不等于「对端内容更新」，
// 只看时间会让旧副本把新状态盖回去。双判的口径是：hash 相同 = 同一条结论同一份内容
// （重复导入 → dup，一位都不改、也不推进 updated_at）；hash 不同才看时间与状态。
func noteSyncHash(n store.Note) string {
	return store.Hash(store.Normalize(n.Text) + "\x00" + n.State + "\x00" + n.Tags)
}

// normalizeTombstoneProject 墓碑认领键的 project 归一：与笔记导入侧
// store.NormalizeNoteProject 同一口径（否则墓碑拦截键与笔记认领键对不上）。
// 墓碑不带 scope：本地存在该目录的绝对路径按 scope='repo' 原样保留（仓库记忆的
// project 故意存仓库根绝对路径），其余按普通项目名归一；空值保持空（留给
// ImportTombstone 报错，不能缺省成 "*" 放大删除/拦截范围）。
func normalizeTombstoneProject(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	scope := ""
	if filepath.IsAbs(p) {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			scope = "repo"
		}
	}
	return store.NormalizeNoteProject(p, scope)
}

func syncImportCmd() *cobra.Command {
	var dbPath, inPath string
	var dry, noReindex, applyTombstones bool
	c := &cobra.Command{
		Use:   "import [文件]",
		Short: "导入同步记录（只增不删；按内容认领；不复活被推翻的结论）",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// 位置参数同上：文档里就是 `mnemo sync import /tmp/x.json` 这么写的。
			if len(args) == 1 {
				if inPath != "-" && inPath != args[0] {
					return fmt.Errorf("给了位置参数 %q 又给了 --in %q，只留一个", args[0], inPath)
				}
				inPath = args[0]
			}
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
			var nNoteNew, nNoteDup, nNoteUpd, nNotePinnedSkip, nNoteConflict, nNoteTombSkip int
			var noteConflicts []string
			var nFactNew, nFactDup, nFactUpd, nFactConflict, nFactDangling int
			var nPageNew, nPageUpd, nPageSame int
			var nQueryNew, nQueryDup, nQueryNoSession int
			var nRelNew, nRelSame, nRelNoNote int
			var nTombNew, nTombDup, nTombDel int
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
					n := *it.Note
					kind := n.Kind
					if kind == "" {
						kind = "fact"
					}
					// 认领键 = (project, kind, 正文)；带上 kind 是因为同一句话在两个项目里
					// 可能被归成不同 kind，只按正文认领会让两端互盖 kind。
					// 写入口径统一走 NormalizeNoteProject（与 AddNote 一致）。
					n.Project = store.NormalizeNoteProject(n.Project, n.Scope)
					// P5①：同认领键已墓碑标记删除 → 不新增、不复活。
					if tomb, err := db.NoteTombstoned(n.Project, kind, n.Text); err != nil {
						return err
					} else if tomb {
						nNoteTombSkip++
						continue
					}
					cur, err := db.NoteByTextKind(n.Project, kind, n.Text)
					if err != nil {
						return err
					}
					if cur != nil {
						// 对端没带 state（老版本导出 / 手写 jsonl）时不能拿空串去比：空 state 视同
						// 「没提状态」，按本机 state 补齐。否则 hash 永远不等、每轮都记一次「更新」，
						// 而 UpdateNoteFromSync 的 WHERE NOT(...) 让它 0 行生效、updated_at 永不前进
						// —— 计数虚增且永不收敛。
						if n.State == "" {
							n.State = cur.State
						}
						// P5 ④（2026-12-31）：认领比较改成 updated_at + 正文 hash 双判：
						//   - hash 相同（正文/状态/标签一字未改）⇒ 同一条结论的重复导入，dup 不互盖
						//     （对端时钟快也没用：内容没变就不改本机任何一位、不推进 updated_at）；
						//   - hash 不同时才看时间：时间不前进 = 时钟漂移的旧副本，不覆盖；但两侧状态
						//     不同时留一条**冲突**（对齐事实侧 nFactConflict 口径，不静默吞掉）。
						if noteSyncHash(n) == noteSyncHash(*cur) {
							nNoteDup++
							continue
						}
						switch {
						case cur.Pinned:
							// 人编辑过的条目不被对端改：这正是 pinned 的语义。
							nNotePinnedSkip++
						case n.UpdatedAt <= cur.UpdatedAt:
							if n.State != "" && n.State != cur.State {
								// 两边状态对不上但本机更新（或时间戳相同）：不盖，记账留人裁决。
								nNoteConflict++
								noteConflicts = append(noteConflicts, fmt.Sprintf("  - %s/%s %q：本机 %s（updated_at %d）· 对端 %s（updated_at %d）",
									n.Project, kind, clipText(n.Text, 40), cur.State, cur.UpdatedAt, n.State, n.UpdatedAt))
							} else {
								nNoteDup++
							}
						case n.State != "" && n.State != cur.State:
							// 状态变了且时间前进：采纳（同步该干的事），但留一行报告，别静默。
							if !dry {
								if err := db.UpdateNoteFromSync(cur.ID, n.State, n.Tags, n.UpdatedAt); err != nil {
									return err
								}
							}
							nNoteUpd++
						default:
							// hash 不同但状态一致、时间前进：只能是标签变了（认领键含正文，正文没变）。
							// 采纳（只更 tags/updated_at），不能按 dup 静默丢弃（P5 ④ 的 hash 双判就是
							// 为区分「一字未改」与「有变更」）。
							if !dry {
								if err := db.UpdateNoteFromSync(cur.ID, cur.State, n.Tags, n.UpdatedAt); err != nil {
									return err
								}
							}
							nNoteUpd++
						}
						continue
					}
					if dry {
						nNoteNew++
						continue
					}
					n.ID = 0
					n.Pinned = false // 别人的"钉住"不该钉住我的库
					n.Kind = kind
					// 来源会话不在本机 → 记成"来源在别的机器"（source_foreign）。
					// sync 只搬结论层，不搬 transcript，所以这是**正常形态**而不是 orphan：
					// 不记这一位，`note verify` 会把对端记忆全报成孤儿，orphan 降权一开就打死它们。
					if n.SourceSession != "" && !db.HasSession(n.SourceSession) {
						n.SourceForeign = true
					}
					if _, err := db.AddNote(n); err != nil {
						return fmt.Errorf("第 %d 行导入笔记失败：%w", line, err)
					}
					nNoteNew++
				case "note_rel":
					if it.Rel == nil || strings.TrimSpace(it.Rel.Kind) == "" {
						continue
					}
					src, err := db.NoteByTextKind(it.Rel.Src.Project, it.Rel.Src.Kind, it.Rel.Src.Text)
					if err != nil {
						return err
					}
					dst, err := db.NoteByTextKind(it.Rel.Dst.Project, it.Rel.Dst.Kind, it.Rel.Dst.Text)
					if err != nil {
						return err
					}
					if src == nil || dst == nil {
						// 两端没都在本机：边写不了（note_links 没有外键，写悬空边只会让显示侧崩）。
						// 这不是错误 —— 导出是按笔记导的，边可能比笔记先到。
						nRelNoNote++
						continue
					}
					if dry {
						// dry 预演复用与 DeclareNoteRel 同一份校验/新建口径（store.PreviewNoteRel）：
						// 已存在的边计已存在，非法边（缺证据等）与真跑一样报错，不虚报新增。
						created, err := db.PreviewNoteRel(store.NoteRel{
							Src: src.ID, Dst: dst.ID, Kind: it.Rel.Kind,
							Evidence: it.Rel.Evidence, Why: it.Rel.Why,
						})
						if err != nil {
							return fmt.Errorf("第 %d 行导入声明边失败：%w", line, err)
						}
						if created {
							nRelNew++
						} else {
							nRelSame++
						}
						continue
					}
					created, err := db.DeclareNoteRel(store.NoteRel{
						Src: src.ID, Dst: dst.ID, Kind: it.Rel.Kind,
						Evidence: it.Rel.Evidence, Why: it.Rel.Why,
					})
					if err != nil {
						return fmt.Errorf("第 %d 行导入声明边失败：%w", line, err)
					}
					if created {
						nRelNew++
					} else {
						nRelSame++
					}
				case "fact":
					if it.Fact == nil {
						continue
					}
					if dry {
						// dry 预演直接复用 ImportFact 的归一/校验/认领口径（store.PreviewFact）：
						// project 空串缺省 "*"、claim/subject trim 校验、state 缺省 active、
						// 来源会话不在本机都算出来 —— 与真跑逐位一致，否则（如 project 为空）
						// 预演认领不到就系统性算成「新增」而真跑认到 "*" 下的旧事实。
						res, err := db.PreviewFact(*it.Fact)
						if err != nil {
							return fmt.Errorf("第 %d 行导入事实失败：%w", line, err)
						}
						switch res {
						case store.ImportNew:
							nFactNew++
						case store.ImportFactDangling:
							nFactNew++
							nFactDangling++
						case store.ImportUpdated:
							nFactUpd++
						case store.ImportConflict:
							nFactConflict++
						case store.ImportDup:
							nFactDup++
						}
						continue
					}
					res, err := db.ImportFact(*it.Fact)
					if err != nil {
						return fmt.Errorf("第 %d 行导入事实失败：%w", line, err)
					}
					switch res {
					case store.ImportNew:
						nFactNew++
					case store.ImportFactDangling:
						nFactNew++
						nFactDangling++
					case store.ImportUpdated:
						nFactUpd++
					case store.ImportConflict:
						nFactConflict++
					case store.ImportDup:
						nFactDup++
					}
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
					// 比较 **updated_at 而不是 revision**：revision 是本机自增的版本号
					// （AddPage 恒从 1 起、UpdatePage +1），跨机比它永远对不上 —— 实测
					// 用 revision 判会让每一轮同步都把 20 页"更新"一次（非幂等，还会往
					// page_revisions 里灌一堆 sync: 版本）。
					if p.UpdatedAt <= cur.UpdatedAt {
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
						// dry 预演复用 ImportQuery 的会话存在性与 (session_id, q_norm) 幂等口径
						// （store.PreviewQuery）：已存在的合成问计已存在，不再一律虚报新增。
						res, err := db.PreviewQuery(q)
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
				case "tombstone":
					if it.Tombstone == nil {
						continue
					}
					tb := *it.Tombstone
					tb.Project = normalizeTombstoneProject(tb.Project)
					if dry {
						// dry 预演直接复用 ImportTombstone 的校验/认领口径（store.PreviewTombstone）：
						// hash-only 墓碑按 text_hash 认领，认领命中 + --apply-tombstones 才计删除传播，
						// 本地已有墓碑计已存在 —— 口径与真跑逐位一致。
						res, err := db.PreviewTombstone(tb, applyTombstones)
						if err != nil {
							return fmt.Errorf("第 %d 行导入墓碑失败：%w", line, err)
						}
						switch res {
						case store.ImportUpdated:
							nTombDel++
						case store.ImportNew:
							nTombNew++
						case store.ImportDup:
							nTombDup++
						}
						continue
					}
					res, err := db.ImportTombstone(tb, applyTombstones)
					if err != nil {
						return fmt.Errorf("第 %d 行导入墓碑失败：%w", line, err)
					}
					switch res {
					case store.ImportUpdated:
						nTombDel++
					case store.ImportNew:
						nTombNew++
					case store.ImportDup:
						nTombDup++
					}
				default:
					return fmt.Errorf("第 %d 行的 kind=%q 不认识（只支持 note/note_rel/fact/page/query/tombstone）", line, it.Kind)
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
			fmt.Fprintf(w, "  笔记：新增 %d、更新 %d、已存在 %d、pinned 拒改 %d、冲突 %d、墓碑拦下 %d\n",
				nNoteNew, nNoteUpd, nNoteDup, nNotePinnedSkip, nNoteConflict, nNoteTombSkip)
			fmt.Fprintf(w, "  事实：新增 %d（其中来源会话不在本机 %d）、否定更新 %d、已存在 %d、不复活 %d\n",
				nFactNew, nFactDangling, nFactUpd, nFactDup, nFactConflict)
			fmt.Fprintf(w, "  页：新增 %d、更新 %d、无需更新 %d\n", nPageNew, nPageUpd, nPageSame)
			fmt.Fprintf(w, "  合成问：新增 %d、已存在 %d、会话不在本地 %d\n", nQueryNew, nQueryDup, nQueryNoSession)
			fmt.Fprintf(w, "  声明边：新增 %d、已存在 %d、两端没都在本机 %d\n", nRelNew, nRelSame, nRelNoNote)
			fmt.Fprintf(w, "  墓碑：新增 %d、已存在 %d、删除传播 %d\n", nTombNew, nTombDup, nTombDel)
			if len(origins) > 0 {
				var parts []string
				for k, v := range origins {
					parts = append(parts, fmt.Sprintf("%s=%d", k, v))
				}
				fmt.Fprintf(w, "  来源：%s\n", strings.Join(parts, " "))
			}
			if !dry {
				_ = db.MarkSynced(time.Now().UnixMilli())
				// P5 ③（2026-12-31）：非 dry 导入成功后自动重索引，否则新导入的笔记
				// text_bigram 是空的（中文 FTS 搜不到）—— 用户得记得手动 `note reindex`。
				// --no-reindex 可关这一尾部步骤。
				if !noReindex {
					if n, rerr := db.ReindexNotes(); rerr != nil {
						fmt.Fprintf(w, "  重索引失败：%v（可稍后手动 `mnemo note reindex`）\n", rerr)
					} else {
						fmt.Fprintf(w, "  重索引：笔记 %d 条\n", n)
					}
				}
			}
			if nNoteConflict > 0 {
				fmt.Fprintln(w, "提示：有笔记两侧状态相反且本机不旧（对端是旧副本或时间戳相同）—— 没覆盖，需要人裁决：")
				for _, s := range noteConflicts {
					fmt.Fprintln(w, s)
				}
				fmt.Fprintln(w, "      `mnemo note ls --all` 看两边，或在对端重跑导出后再导一次。")
			}
			if nFactConflict > 0 {
				fmt.Fprintln(w, "提示：有事实两侧状态相反（本机已否定、对端还是 active）—— 没复活，需要人裁决：")
				fmt.Fprintln(w, "      `mnemo fact ls --all` 看时间线，或在对端重跑一次抽取。")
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
	f.StringVarP(&inPath, "in", "i", "-", "输入文件（默认 stdin；也可以当位置参数给）")
	f.BoolVar(&dry, "dry", false, "只统计，不写入")
	f.BoolVar(&noReindex, "no-reindex", false, "导入后不自动重索引笔记（默认重索引：不重算的话中文 FTS 搜不到新导的尾巴）")
	f.BoolVar(&applyTombstones, "apply-tombstones", false, "对端墓碑也删本地同认领键的笔记（默认只记墓碑不删：外部删除不无条件生效）")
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
			fmt.Fprintf(w, "可同步：笔记 %d、事实 %d、页 %d、合成问 %d\n", s.Notes, s.Facts, s.Pages, s.Queries)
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
