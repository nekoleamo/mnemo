package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/adapters/sources"
	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/docs"
	"github.com/nekoleamo/mnemo/internal/extract"
	"github.com/nekoleamo/mnemo/internal/maint"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// maintainCmd 记忆保鲜：把"索引 → 派生层"这一套按需跑一遍。
//
// 设计理由写在 internal/maint 的包注释里。一句话：开源产品不该让用户自己写 cron。
// 用户正常用 agent 的时候，`inject`（每轮）与 `mcp`（常驻）会顺带触发它；
// 这个命令本身是"手动跑一次"和"被触发时的实际执行体"。
func maintainCmd() *cobra.Command {
	var dbPath string
	var dry, full, force, captureOnly, retitleTitles bool
	c := &cobra.Command{
		Use:   "maintain",
		Short: "记忆保鲜：按需跑索引 + 派生层（inject/mcp 会自动触发）",
		Long: `保鲜维护：增量索引各采集源 → 刷新模板问 → 给过期页打标记。

默认只在"距上次维护超过间隔（默认 30 分钟）"时才真的干活；--force 无视间隔。
不加 --force 时如果不需要跑，会打印原因并直接退出（这样 inject 触发时不会白干活）。

为什么不做成定时任务：本项目默认零常驻、idle CPU 0%。保鲜靠"用户在用 agent 时顺带做"，
用不着也不该让用户自己写 cron / launchd / Task Scheduler。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if retitleTitles && captureOnly {
				return fmt.Errorf("--retitle-titles 与 --capture-only 不能同时使用（一个是存量标题回填，一个是注册源增量采集）")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()

			now := time.Now()
			if retitleTitles {
				// 一次性回填：不看维护间隔，直接干活。
			} else if captureOnly {
				if !force {
					due, why := maint.CaptureDue(db, now)
					if !due && !dry {
						fmt.Fprintf(out, "跳过仅采集：%s\n", why)
						return nil
					}
					if !due {
						fmt.Fprintf(out, "（dry）现在不该仅采集：%s\n", why)
					}
				}
			} else if !force {
				due, why := maint.Due(db, now)
				if !due && !dry {
					fmt.Fprintf(out, "跳过维护：%s\n", why)
					return nil
				}
				if !due {
					fmt.Fprintf(out, "（dry）现在不该跑：%s\n", why)
				}
			}
			// 锁：被 inject/mcp 拉起时**由父进程持有**（避免父进程退出后没人管），
			// 所以子进程（MNEMO_MAINT_CHILD=1）不再抢锁 —— 否则会自己挡住自己。
			// 对手动 `mnemo maintain` 来说锁仍然必要：两个终端同时跑会互相踩派生层。
			if os.Getenv("MNEMO_MAINT_CHILD") != "1" {
				release, ok, err := maint.Lock(dbPath)
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintln(out, "跳过维护：另一个进程正在跑（锁未过期）")
					return nil
				}
				defer release()
			}
			if dry {
				switch {
				case retitleTitles:
					machine, total, err := countRetitleCandidates(db)
					if err != nil {
						fmt.Fprintf(out, "（dry）无法统计标题：%v\n", err)
					} else {
						fmt.Fprintf(out, "（dry）会做：回填机器形状标题（检查 %d 条，其中机器形状 %d 条）\n", total, machine)
					}
				case captureOnly:
					fmt.Fprintln(out, "（dry）会做：只做登记源的增量索引（不碰卡片/笔记/文档派生层）")
				default:
					fmt.Fprintln(out, "（dry）会做：增量索引各源 → 刷新模板问 → 给过期页打标记")
				}
				fmt.Fprintf(out, "采集滞后：%d 分钟\n", maint.CaptureLagMinutes(db))
				return nil
			}
			if retitleTitles {
				return runRetitleTitles(db, out)
			}
			if captureOnly {
				doneAt, note, lag, err := runCaptureOnly(db, out)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "采集滞后：%d 分钟\n", lag)
				if err := maint.RecordCaptureLag(db, lag); err != nil {
					return err
				}
				if err := maint.MarkCaptureDone(db, doneAt, note); err != nil {
					return err
				}
				fmt.Fprintf(out, "仅采集完成：%s\n", note)
				return nil
			}
			t0 := time.Now()
			var notes []string

			// 0) 先把 inject 追加的反馈落库（feedback.jsonl → query_log/inject_log）。
			//    放在最前面：后面几步的判断（零命中分析）要看这批数据，而且它最便宜。
			if n, err := db.DrainFeedback(store.FeedbackPath(dbPath)); err != nil {
				fmt.Fprintf(out, "  反馈落库失败：%v（继续）\n", err)
			} else if n > 0 {
				notes = append(notes, fmt.Sprintf("反馈 +%d 条", n))
				if sum, err := db.FeedbackSummaryOf(time.Now().Add(-7*24*time.Hour).UnixMilli(), 5); err == nil {
					_ = db.MetaSet("feedback_summary", sum.OneLine())
				}
			}

			// 1) 增量索引：用**库里登记的采集源**，不是写死路径
			//    （用户可能只装了 claude、或把 pi 会话放在别处）
			//
			//    首次跑（库里没有源）先探测本机：这条是"只配了 MCP 的用户"唯一的活路 ——
			//    他们永远不会去跑 `mnemo init --pi-root …`。
			if _, err := ensureDetectedSources(db, out); err != nil {
				return err
			}
			srcs, err := db.SourcesAll()
			if err != nil {
				return err
			}
			beforeIDs := snapshotSessionIDs(db)
			var disabled []string
			for _, s := range srcs {
				if s.Kind != "jsonl" {
					continue
				}
				if !s.Enabled {
					fmt.Fprintf(out, "  源 %s 已停用，跳过\n", s.ID)
					disabled = append(disabled, s.ID)
					continue
				}
				st, err := runIndexSource(db, s.ID, s.Root)
				if err != nil {
					fmt.Fprintf(out, "  源 %s 索引失败：%v（继续）\n", s.ID, err)
					continue
				}
				fmt.Fprintf(out, "  源 %s：文件 %d（跳过 %d）新增会话 %d 事件 %d\n",
					s.ID, st.Files, st.Skipped, st.Sessions, st.Events)
				printBadFiles(out, st)
				if st.Events > 0 {
					notes = append(notes, fmt.Sprintf("%s +%d 事件", s.ID, st.Events))
				}
			}
			lag := maxNewSessionLagMin(db, beforeIDs, time.Now())
			fmt.Fprintf(out, "采集滞后：%d 分钟\n", lag)
			if err := maint.RecordCaptureLag(db, lag); err != nil {
				return err
			}
			capNote := "全量维护已采集"
			if len(notes) > 0 {
				capNote = strings.Join(notes, " · ")
			}
			if len(disabled) > 0 {
				capNote += fmt.Sprintf("（跳过停用源 %d 个：%s）", len(disabled), strings.Join(disabled, "、"))
			}
			// 全量维护已经做过了登记源的增量索引，同步推进仅采集计时，避免下一次探测再白 pull 一轮空快道。
			if err := maint.MarkCaptureDone(db, time.Now(), capNote); err != nil {
				return err
			}

			// 2) 模板问：零模型、0.4 s。它是 base 档的"合成问"主力之一，过期会让表达类查询变差。
			//    注意 buildTemplateQueries 的 Added 是"生成了多少条"（幂等写入，重复的不计数），
			//    所以这里按**库内条数差**报告，否则每次都会说"+2804"，看着像在刷数据。
			before := countTemplateQueries(db)
			if _, err := buildTemplateQueries(db, templateMaxQ, 100000, false, nil); err == nil {
				if delta := countTemplateQueries(db) - before; delta > 0 {
					notes = append(notes, fmt.Sprintf("模板问 +%d", delta))
				}
			}

			// 2.5) doc2query 待补可见：它是 base 档**唯一**的复述类通道（模板问只抵得上模型的 1/3），
			//      但要跑模型的离线批处理，维护里不能自动调模型。能做的是把"缺多少"写进维护结果，
			//      否则这一层悄悄停在装库那天，用户只感觉到"换个说法就找不到了"。
			if backlog, err := db.Doc2QueryBacklog(); err == nil && backlog > 0 {
				notes = append(notes, fmt.Sprintf("doc2query 待补 %d 会话", backlog))
			}
			// 2.6) 英文关键词（source=doc2query-en）：base 档英文复述全靠它（§63），
			//      但同样要跑离线模型，所以只报缺口。以前这层靠 scripts/gen-en-set.py 兼职，
			//      新会话永远拿不到英文关键词（doctor 报 322/384 只降不升）。
			if backlog, err := db.EnSynthBacklog(); err == nil && backlog > 0 {
				notes = append(notes, fmt.Sprintf("英文关键词待补 %d 会话（mnemo synth export --lang en）", backlog))
			}
			// 2.7) 事实层缺口（§93）：同样要跑模型，所以只报不跑。
			//      只在能力**开着**时报 —— 没开的人不该被这条常驻信息打扰。
			if modelcfg.Enabled(db, "fact-extract") {
				if n, err := db.SessionsWithoutFacts(20); err == nil && n > 0 {
					notes = append(notes, fmt.Sprintf("事实层待抽 %d 会话（mnemo fact build --export …）", n))
				}
			}

			// 2.5) 标题伪文档（v9）：会话数变了就重建（纯 SQL、毫秒级、不调模型）。
			//      放在文档层之前：它比文档索引便宜，先做便宜的事。
			if with, total, err := db.TitleCoverage(); err == nil && with != total {
				if n, err := db.RebuildSessionTitles(); err != nil {
					fmt.Fprintf(out, "  标题伪文档刷新失败：%v（继续）\n", err)
				} else {
					notes = append(notes, fmt.Sprintf("标题伪文档 %d/%d", n, total))
				}
			}

			// 3) 文档层：登记过的目录顺手增量索引（默认没有登记 = 什么都不做）
			//
			//    这一步是"doc 默认开"能成立的前提：tail 模式默认开着，但库里没文档就永远是空的。
			//    让用户记住"每周手动 doc index"和让他写 cron 是一个毛病，所以跟着维护走。
			if roots, err := db.DocRoots(); err == nil && len(roots) > 0 {
				for _, root := range roots {
					if _, statErr := os.Stat(root); statErr != nil {
						continue // 目录没了就跳过（不报错：换机器/挪盘很常见）
					}
					res, idxErr := docs.Index(db, docs.Opt{Root: root})
					if idxErr != nil {
						fmt.Fprintf(out, "  文档 %s 索引失败：%v（继续）\n", root, idxErr)
						continue
					}
					if res.Added+res.Updated+res.Deleted > 0 {
						notes = append(notes, fmt.Sprintf("文档 +%d/~%d/-%d", res.Added, res.Updated, res.Deleted))
						fmt.Fprintf(out, "  文档 %s：新增 %d 更新 %d 跳过 %d 删除 %d（%d 段）\n",
							root, res.Added, res.Updated, res.Skipped, res.Deleted, res.Chunks)
					}
				}
			}

			// 3.5) 文档段向量增量（A2，pro 档）：只补"改过/新增"的文件，每轮最多 40 个。
			//
			//     为什么接在维护里：不改这一段的话，用户改了文档就得记得手动
			//     `vector build --kind doc` —— 那是"把保鲜外包给用户"，和 doc roots
			//     自动索引同一个教训。base 档 / 没配 embedding 时直接跳过（零模型承诺）。
			if n, verr := incrementalDocVectors(cmd.Context(), db, 40); verr != nil {
				fmt.Fprintf(out, "  文档向量增量失败：%v（继续）\n", verr)
			} else if n > 0 {
				notes = append(notes, fmt.Sprintf("文档向量 +%d 文件", n))
			}

			// 4) 页的新鲜度标记（只标记，不改人工页正文 —— 见 page refresh 的注释）
			if stale, cleared, err := markStalePages(db); err == nil {
				if stale > 0 {
					notes = append(notes, fmt.Sprintf("页 %d 条转为过期", stale))
				}
				if cleared > 0 {
					notes = append(notes, fmt.Sprintf("页 %d 条过期清除", cleared))
				}
			}

			// 4.5) 会话卡：零模型从 events/sessions 算出的一眼摘要（召回第 6 条增强通道）。
			//      只建"没有卡 or 卡比会话旧"的，所以成本随新增量走。每次最多 100 张
			//      （实测 482 会话全量建约 1.5 s），剩下的留给下一轮。
			if n, err := digest.BuildCards(db, 100); err != nil {
				fmt.Fprintf(out, "  会话卡建卡失败：%v（继续）\n", err)
			} else if n > 0 {
				notes = append(notes, fmt.Sprintf("会话卡 +%d", n))
			}

			// 4.55) 笔记之间的边 + importance（零模型：链接化 + 重要度打分）。
			//       只在"笔记集合变了"时重算（按去重后的文本数当指纹）：边是 O(n²) 的，
			//       每轮都算纯浪费，而笔记没变时算出来也是一样的。
			if texts, err := db.NoteTextSet(); err == nil && len(texts) > 1 {
				fp := fmt.Sprintf("%d", len(texts))
				if last, _ := db.MetaGet("note_links_count"); last != fp {
					if edges, notesCount, err := db.BuildNoteLinks(0, 0); err != nil {
						fmt.Fprintf(out, "  笔记建边失败：%v（继续）\n", err)
					} else if edges > 0 {
						notes = append(notes, fmt.Sprintf("笔记边 %d 条（%d 条笔记）", edges, notesCount))
						_ = db.MetaSet("note_links_count", fp)
					}
				}
			}

			// 4.58) 实体提及（B1）：零模型、按 (src_kind, src_id) 水位增量。
			//       放在卡片/笔记之后：这一轮新产生的东西先进库，再一起抽。
			//       每类源最多 400 行 —— 一轮几千条提及在大库上要几秒，剩下的留给下一轮。
			if st, err := db.ExtractEntities(400); err != nil {
				fmt.Fprintf(out, "  实体抽取失败：%v（继续）\n", err)
			} else if st.Notes+st.Facts+st.DocChunks > 0 {
				notes = append(notes, fmt.Sprintf("实体提及 +%d（%d 行源）", st.Mentions, st.Notes+st.Facts+st.DocChunks))
			}
			// 4.6) 笔记升降级：provisional 被命中够多次就升 accepted（用反馈日志判）。
			//      只升不降：降级会让人确认过的结论突然减权，那只有人能判。
			if up, err := promoteNotesByFeedback(db); err != nil {
				fmt.Fprintf(out, "  笔记升降级失败：%v（继续）\n", err)
			} else if up > 0 {
				notes = append(notes, fmt.Sprintf("笔记升 accepted %d 条", up))
			}

			// 5) 笔记候选：零模型抽取 + 三档自动定级（这条是"笔记不再靠人手动 promote"）
			//
			//    为什么放在维护里：人要记得每周跑一次 `note propose`，和让人写 cron 是一个毛病。
			//    每轮只看上次维护之后的会话（Since=LastRun），所以成本随新增量而不是库总量增长。
			if n, err := autoProposeNotes(db); err != nil {
				fmt.Fprintf(out, "  笔记候选失败：%v（继续）\n", err)
			} else if n > 0 {
				notes = append(notes, fmt.Sprintf("笔记候选 +%d", n))
			}

			// 6) 向量增量（pro 档 + 配了 embedding 才有；每轮限量，剩下的留给下一轮）
			if n, err := incrementalVectors(cmd.Context(), db, 30); err != nil {
				hint := ""
				if strings.Contains(err.Error(), "no such table") {
					hint = " → 库缺对象，跑 mnemo db repair 再试"
				}
				fmt.Fprintf(out, "  向量增量跳过：%v%s\n", err, hint)
			} else if n > 0 {
				notes = append(notes, fmt.Sprintf("向量 +%d 会话", n))
			}

			// 7) 笔记改写（pro 档、显式开启、配了 llm_cmd 才跑）
			if n, err := runRefineJob(db, dbPath, out); err != nil {
				fmt.Fprintf(out, "  笔记改写失败：%v（继续）\n", err)
			} else if n > 0 {
				notes = append(notes, fmt.Sprintf("笔记改写 %d", n))
			}

			// 7.2) 两段式模型能力的自动轮（事实层 / 合成问 / 卡片首写 / 模型写页）：
			//      以前这些步骤只能靠人照着提示一句句抄命令，结果长期是空的。
			//      现在每轮各跑一轮（每项限量），前提是能力开着 + 配了 llm_cmd（见 llmauto.go）。
			//      MNEMO_LLM_AUTO=0 关掉：那四条命令花的是用户的钱，得给一个总闸。
			notes = append(notes, runLLMAuto(cmd.Context(), db, dbPath, out)...)

			// 7.5) 定期评测：`mnemo bench schedule --set X` 登记过才跑（每 N 天一次）。
			//      为什么要自动化：评测成绩落库之后 doctor 才能说"成绩过期了没有"，
			//      而"每周手动跑一次"是会忘的（§41 的教训）。杀进后台，不等它。
			if due := evalDue(db); len(due) > 0 {
				// 一个子进程按顺序跑完所有过期的集：并发起 N 个子进程会互相抢同一个库 + 同一份重排服务。
				// 走 `bench auto`（冻结快照 → 在快照上跑 → 搬回），不要直接 `bench eval --db 活库`：
				// 后者会被 guardLiveDB 与 preflight 拒（2026-12-08 审查）。
				if spawnSelf("bench", "auto", "--db", dbPath, "--files", strings.Join(due, ","), "--quiet") {
					names := make([]string, 0, len(due))
					for _, f := range due {
						names = append(names, filepath.Base(f))
					}
					notes = append(notes, fmt.Sprintf("评测已在后台跑 %d 套：%s（冻结快照上量，完了搬回；日志 %s）",
						len(due), strings.Join(names, " "), benchAutoLogPath()))
				}
			}

			// 8) 派生页：`--full` 或"到期且有新会话"时增量更新（页 id 稳定，见 store.UpsertClusterPages）。
			//
			//    以前只有 --full 会重建，于是派生页永远是"上次手动跑那天的样子"。
			//    现在两道闸：距上次 ≥N 天（默认 1 天）**且**新增会话 ≥M 个（默认 5）——
			//    没新会话就不重算（重算只会白花 1~2 s，且可能让页标题抖动）。
			if full || pagesDue(db) {
				if pages, err := clusterPagesForRefresh(db, 4, 20); err == nil {
					if added, updated, removed, err := db.UpsertClusterPages(pages); err == nil {
						notes = append(notes, fmt.Sprintf("派生页 +%d/~%d/-%d", added, updated, removed))
						_ = db.MetaSet(metaPagesAt, strconv.FormatInt(time.Now().UnixMilli(), 10))
					} else {
						// 静默失败是头号敌人：这里以前什么都不打印，于是"派生页没更新"查不出原因
						fmt.Fprintf(out, "  派生页写入失败：%v\n", err)
					}
				} else {
					fmt.Fprintf(out, "  派生页重建跳过：%v\n", err)
				}
			}

			// 8.5) 会话 ↔ 提交：从 `git commit` 的输出里抽 sha（零模型、纯文本）。
			//      派生表，可随时重扫；这里只处理最近的 20000 条候选事件（≈ 每次维护几十 ms），
			//      第一次接上线时用 `--full` 会全量扫一遍。
			if commits, err := db.ExtractCommits(commitScanLimit(full)); err != nil {
				fmt.Fprintf(out, "  提交抽取失败：%v\n", err)
			} else if commits > 0 {
				notes = append(notes, fmt.Sprintf("提交 +%d", commits))
			}

			// 9) 敏感串增量扫描（只读，不改库）：新事件入库时就打码了，这一步扫的是
			//    “打码上线之前就躺着的老文本”，把“库里还有多少明文”变成一个会自己收敛的数字
			//    （没游标 = 从 0 开始，大库分几轮扫完，每轮 5000 条）。
			//    真正的清理是显式命令 `mnemo redact --apply` —— 改写用户语料不该在后台自动做。
			if upto, oldHits, _, err := db.RedactProgress(); err == nil {
				if scanned, hits, maxID, _, serr := db.RedactScanEventsAfter(upto, 5000); serr == nil && scanned > 0 {
					_ = db.MarkRedactScanned(maxID, oldHits+hits)
					if hits > 0 {
						notes = append(notes, fmt.Sprintf("敏感串命中 +%d（mnemo redact 看详情）", hits))
					}
				}
			}

			elapsed := time.Since(t0)
			note := "无事可做"
			if len(notes) > 0 {
				note = strings.Join(notes, " · ")
			}
			if err := maint.MarkDone(db, time.Now(), note); err != nil {
				return err
			}
			fmt.Fprintf(out, "维护完成：%s（%s）\n", note, elapsed.Round(time.Millisecond))
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.BoolVar(&dry, "dry", false, "只看会不会跑，不执行")
	f.BoolVar(&full, "full", false, "连派生页一起重建（较重，默认不做）")
	f.BoolVar(&force, "force", false, "无视间隔，立刻跑")
	f.BoolVar(&captureOnly, "capture-only", false, "只做登记源的增量索引（不碰卡片/笔记/文档派生层；inject/mcp 快道用，默认间隔 5 分钟）")
	f.BoolVar(&retitleTitles, "retitle-titles", false, "一次性回填存量垃圾标题：把 ProbeSkipReason 判为机器形状的标题换成首个自然语言 user turn（改到 >0 条时立即重建标题伪文档）")
	return c
}

// countRetitleCandidates --dry 预演：数全部非空标题与其中被 ProbeSkipReason 判为机器形状的条数。
func countRetitleCandidates(db *store.DB) (machine, total int, err error) {
	rows, err := db.R().Query(`SELECT COALESCE(title,'') FROM sessions WHERE deleted_at IS NULL AND COALESCE(title,'') <> ''`)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err = rows.Scan(&t); err != nil {
			return 0, 0, err
		}
		total++
		if store.TitleShapeSkip(t) != "" {
			machine++
		}
	}
	if err = rows.Err(); err != nil {
		return 0, 0, err
	}
	return machine, total, nil
}

// snapshotSessionIDs 记下索引前的会话 id 集合，用于算“本次新增会话”的采集滞后。
func snapshotSessionIDs(db *store.DB) map[string]bool {
	out := map[string]bool{}
	rows, err := db.R().Query(`SELECT id FROM sessions`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// maxNewSessionLagMin 本次新增会话里 ended_at 距今的最大分钟数（>=0；没新增 = 0）。
func maxNewSessionLagMin(db *store.DB, before map[string]bool, now time.Time) int {
	rows, err := db.R().Query(`SELECT id, COALESCE(ended_at, started_at) FROM sessions WHERE deleted_at IS NULL`)
	if err != nil {
		return 0
	}
	defer rows.Close()
	max := 0
	for rows.Next() {
		var id string
		var ts int64
		if rows.Scan(&id, &ts) != nil || before[id] || ts <= 0 {
			continue
		}
		min := int(now.Sub(time.UnixMilli(ts)).Minutes())
		if min < 0 {
			min = 0
		}
		if min > max {
			max = min
		}
	}
	return max
}

// runCaptureOnly 仅采集快道：只做登记源的增量索引，不碰反馈落库/模板问/卡片/笔记/文档等派生层。
func runCaptureOnly(db *store.DB, out io.Writer) (time.Time, string, int, error) {
	if _, err := ensureDetectedSources(db, out); err != nil {
		return time.Time{}, "", 0, err
	}
	srcs, err := db.SourcesAll()
	if err != nil {
		return time.Time{}, "", 0, err
	}
	before := snapshotSessionIDs(db)
	var notes []string
	var disabled []string
	for _, s := range srcs {
		if s.Kind != "jsonl" {
			continue
		}
		if !s.Enabled {
			fmt.Fprintf(out, "  源 %s 已停用，跳过\n", s.ID)
			disabled = append(disabled, s.ID)
			continue
		}
		st, err := runIndexSource(db, s.ID, s.Root)
		if err != nil {
			fmt.Fprintf(out, "  源 %s 索引失败：%v（继续）\n", s.ID, err)
			continue
		}
		if st.Sessions > 0 || st.Events > 0 {
			fmt.Fprintf(out, "  源 %s：文件 %d（跳过 %d）新增会话 %d 事件 %d\n",
				s.ID, st.Files, st.Skipped, st.Sessions, st.Events)
		}
		printBadFiles(out, st)
		if st.Events > 0 {
			notes = append(notes, fmt.Sprintf("%s +%d 事件", s.ID, st.Events))
		}
	}
	now := time.Now()
	lag := maxNewSessionLagMin(db, before, now)
	note := "无新增会话"
	if len(notes) > 0 {
		note = strings.Join(notes, " · ")
	}
	if len(disabled) > 0 {
		note += fmt.Sprintf("（跳过停用源 %d 个：%s）", len(disabled), strings.Join(disabled, "、"))
	}
	return now, note, lag, nil
}

// printBadFiles 打印坏文件计数与逐条路径原因。
//
// runIndexSource 的 BadFiles/BadPaths 必须在每个生产调用点露出来，否则坏文件
// 还是被静默跳过（runindexsource-badfiles-badpaths）；口径与 index 命令一致。
// 四个生产调用点全部覆盖：index（自带等价出口）、maintain 两处（此处）、
// feedback adopt --reindex 预索引、setup 首索引；非人类输出（--json）走 badFileWarnings。
func printBadFiles(out io.Writer, st runStats) {
	if st.BadFiles == 0 {
		return
	}
	fmt.Fprintf(out, "    坏文件 %d（已跳过，游标不动，下一轮会重试）\n", st.BadFiles)
	for _, p := range st.BadPaths {
		fmt.Fprintf(out, "      %s\n", p)
	}
}

// badFileWarnings 把坏文件信号并入告警列表（setup 的 rep.Warnings / feedback --json 共用），
// 让非人类输出路径也不会把坏文件丢掉；口径与 printBadFiles 一致。
func badFileWarnings(srcID string, st runStats) []string {
	if st.BadFiles == 0 {
		return nil
	}
	ws := []string{fmt.Sprintf("源 %s 坏文件 %d（已跳过，游标不动，下一轮会重试）", srcID, st.BadFiles)}
	for _, p := range st.BadPaths {
		ws = append(ws, fmt.Sprintf("源 %s 坏文件：%s", srcID, p))
	}
	return ws
}

// runRetitleTitles 一次性回填存量垃圾标题：把 ProbeSkipReason 判为机器形状的标题
// 换成该会话首个自然语言 user turn（全无则不动），并重建标题伪文档。
func runRetitleTitles(db *store.DB, out io.Writer) error {
	type cand struct{ id, title string }
	var list []cand
	rows, err := db.R().Query(`SELECT id, COALESCE(title,'') FROM sessions WHERE deleted_at IS NULL AND COALESCE(title,'') <> ''`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c cand
		if rows.Scan(&c.id, &c.title) == nil {
			list = append(list, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	changed := 0
	machine := 0
	var firstErr error
	for _, c := range list {
		if store.TitleShapeSkip(c.title) == "" {
			continue
		}
		machine++
		var texts []string
		evRows, err := db.R().Query(`SELECT text FROM events WHERE session_id = ? AND role = 'user' AND kind = 'turn' ORDER BY turn_idx, id`, c.id)
		if err != nil {
			continue
		}
		for evRows.Next() {
			var t string
			if evRows.Scan(&t) == nil {
				texts = append(texts, t)
				if store.TitleShapeSkip(t) == "" {
					break
				}
			}
		}
		evRows.Close()
		nt := sources.TitleFrom(texts)
		if nt == "" || nt == c.title || store.TitleShapeSkip(nt) != "" {
			continue
		}
		if _, err := db.W().Exec(`UPDATE sessions SET title = ? WHERE id = ?`, nt, c.id); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		fmt.Fprintf(out, "重写标题 %s：%q → %q\n", c.id, clipText(c.title, 40), clipText(nt, 60))
		changed++
	}
	if changed > 0 {
		if n, err := db.RebuildSessionTitles(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			fmt.Fprintf(out, "标题伪文档已重建：%d 条\n", n)
		}
	}
	fmt.Fprintf(out, "标题回填：检查 %d 条（其中机器形状 %d 条），改掉 %d 条\n", len(list), machine, changed)
	return firstErr
}

// clipText 按字符截断（日志里的长标题只留个开头）。
func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// commitScanLimit 提交抽取每次扫多少条候选事件（--full 时全量）。
func commitScanLimit(full bool) int {
	if full {
		return 0
	}
	return 20000
}

// countTemplateQueries 库内模板问条数（判断"这次维护到底新增了多少"）。
func countTemplateQueries(db *store.DB) int {
	var n int
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM session_queries WHERE source = 'template'`).Scan(&n)
	return n
}

// markStalePages 给"成员会话更新之后又长出新事件"的页打 stale（不动人工页正文）。
func markStalePages(db *store.DB) (stale, cleared int, err error) {
	list, err := db.PageStaleness()
	if err != nil {
		return 0, 0, err
	}
	for _, s := range list {
		if s.Source == "cluster" {
			continue // 派生页靠重建，不靠标记
		}
		want := s.NewEvents > 0
		if want == s.Stale {
			continue
		}
		if err := db.SetPageStale(s.PageID, want); err != nil {
			return stale, cleared, err
		}
		if want {
			stale++
		} else {
			cleared++
		}
	}
	return stale, cleared, nil
}

// clusterPagesForRefresh 聚类 + 抽取式写页，产出待替换的派生页（与 page refresh 同一套）。
func clusterPagesForRefresh(db *store.DB, minSize, maxPages int) ([]store.Page, error) {
	cl, err := retrieve.ClusterSessions(db, retrieve.ClusterOpt{MinSize: minSize, MaxPages: maxPages})
	if err != nil {
		return nil, err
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
	return pages, nil
}

// maybeSpawnMaintain inject 每轮调用：极廉价地判断，需要就 spawn 一次。
//
// 两个额外闸门（都是为了"不打扰"）：
//   - MNEMO_MAINT=0 时直接返回（读 meta 之前就判，省一次查询）；
//   - 两次探测之间至少隔 60 s（meta.maint_probe_at），免得同一分钟内问十句就查十次 meta。
func maybeSpawnMaintain(db *store.DB, dbPath string) {
	if !maint.LoadConfig(db).Enabled {
		return
	}
	// **库比二进制新 = 另有构建动过这个库**（2026-11-26 事故）：旧二进制（schema v8）在每轮
	// inject 时被 spawn 起来做维护，它的迁移链把库升到 v8 并删掉 session_vectors，pro 档召回
	// 掉 6 倍。spawn 之前先比版本号，不一致就绝不写 —— 那种库要用对应版本的二进制去处理。
	if v := dbSchemaVersion(db); v > store.SchemaVersion {
		return
	}
	now := time.Now()
	// 只读打开的入口（inject / mcp）不能写 maint_probe_at，也就不做 60 s 节流：
	// 反正 Due() 只是两次 meta 读 + 一次会话计数，而真该跑的时候还要抢文件锁。
	if !db.ReadOnly() {
		if v, err := db.MetaGet("maint_probe_at"); err == nil && v != "" {
			if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
				if now.Sub(time.UnixMilli(ms)) < 60*time.Second {
					return
				}
			}
		}
		_ = db.MetaSet("maint_probe_at", strconv.FormatInt(now.UnixMilli(), 10))
	}
	// 库里一个源都没有 = 首次使用：先探测登记，否则 Due() 永远说"空库没意义"。
	// 摸的是文件系统（几次 stat），比入库便宜。
	if _, err := ensureDetectedSources(db, nil); err != nil {
		return
	}
	if due, _ := maint.Due(db, now); due {
		spawnMaintFn(dbPath)
		return
	}
	// 全量不到期时跑仅采集快道：只追登记源的增量索引（不碰派生层），
	// 把“会话结束后到下一次 30 分钟维护”的语料丢失窗口缩到 5 分钟。
	if due, _ := maint.CaptureDue(db, now); due {
		spawnCaptureFn(dbPath)
	}
}

// dbSchemaVersion 读库里的 PRAGMA user_version（读不到当 0，不当致命错误）。
func dbSchemaVersion(db *store.DB) int {
	var v int
	if err := db.R().QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0
	}
	return v
}

// spawnMaintFn 是 spawnMaintain 的间接层：只为一件事存在 —— 测试里换成
// "记一笔就好" 的假实现。真去 spawn 会 exec 测试二进制自己（os.Executable()），
// 那会把整套测试递归跑起来。
var spawnMaintFn = spawnMaintain

// spawnCaptureFn 仅采集快道的间接层（与 spawnMaintFn 同理，测试里可换掉）。
var spawnCaptureFn = spawnCaptureOnly

// spawnMaintain 在后台拉起一次维护（`inject` / `mcp` 顺带触发用）。
//
// 三条要求，缺一条就会变成一个让人讨厌的功能：
//  1. **立刻返回**：inject 只有 300 ms 预算，绝不能等维护跑完；
//  2. **只拉起一次**：拿锁再 spawn，避免每轮对话都起一个进程（用户可能一分钟问十次）；
//  3. **彻底脱离**：Setsid + 丢弃 stdin/输出，父进程退出/被超时杀掉都不会带走它、
//     也不会因为管道关闭而挂住（Windows 上不设 Setsid，靠 CREATE_NO_WINDOW 等价物留待后续）。
func spawnMaintain(dbPath string) bool {
	return spawnMaintCmd(dbPath)
}

// spawnCaptureOnly 在后台拉起一次仅采集（与全量维护同一把锁、同一套脱离机制）。
func spawnCaptureOnly(dbPath string) bool {
	return spawnMaintCmd(dbPath, "--capture-only")
}

func spawnMaintCmd(dbPath string, extra ...string) bool {
	release, ok, err := maint.Lock(dbPath)
	if err != nil || !ok {
		return false
	}
	// 先占住"该跑的时间戳"再 spawn：万一 spawn 失败，也不会每轮都重试一次。
	// 真正的完成时间由子进程 MarkDone 覆盖。
	exe, err := os.Executable()
	if err != nil {
		release()
		return false
	}
	args := append([]string{"maintain"}, extra...)
	args = append(args, "--db", dbPath, "--force")
	cmd := exec.Command(exe, args...)
	cmd.Env = maintChildEnv()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = detachedProcAttr()
	if err := cmd.Start(); err != nil {
		release()
		return false
	}
	go func() {
		// 父进程不 wait 子进程，但要把 release 交给子进程去做？不行 —— 锁是文件，
		// 子进程自己也会抢锁会死锁。所以这里等子进程结束后释放（goroutine 不阻塞主流程）。
		_ = cmd.Wait()
		release()
	}()
	return true
}

// maintChildEnv 子进程环境：保留用户环境（PATH/HOME/凭据/区域设置都是 llm_cmd 与本地服务所需，
// 删掉会让自动轮静默降级），只把 MNEMO_MAINT_CHILD 覆盖成唯一一份 1，避免重复键。
func maintChildEnv() []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "MNEMO_MAINT_CHILD=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "MNEMO_MAINT_CHILD=1")
}

// metaPagesAt 派生页上次重建时间（毫秒）。
const metaPagesAt = "pages_built_at"

// pagesDue 派生页该不该重算：距上次 ≥1 天（MNEMO_PAGES_DAYS 可调）且新增会话 ≥5（MNEMO_PAGES_MIN_SESSIONS）。
//
// 为什么两道闸都要：只看时间会在"一整天没新会话"时白算；只看新会话会在
// "一天来了 20 个会话"里反复重算（簇边界跟着抖，页标题也跟着抖）。
func pagesDue(db *store.DB) bool {
	days := envIntDefault("MNEMO_PAGES_DAYS", 1)
	need := envIntDefault("MNEMO_PAGES_MIN_SESSIONS", 5)
	var lastAt int64
	if v, err := db.MetaGet(metaPagesAt); err == nil && v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			lastAt = n
		}
	}
	// 从没建过：只要库里有够多的会话就该建（首次）
	if lastAt == 0 {
		var n int
		_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL`).Scan(&n)
		return n >= need
	}
	if time.Since(time.UnixMilli(lastAt)) < time.Duration(days)*24*time.Hour {
		return false
	}
	var newer int
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL AND started_at > ?1`, lastAt).Scan(&newer)
	return newer >= need
}

// evalDue 定期评测该不该跑：登记过 + 集文件还在 + 距上次落库超过 N 天（或从没跑过）。
//
// 单独一个函数是为了能被测试直接钉住 —— 起子进程那条路在测试里跑不了
// （os.Executable() 是测试二进制），所以"该不该跑"必须与"怎么跑"分离。
// 返回值是**过期的那几套**（空 = 都不用跑）。登记成目录时先展开成文件清单。
func evalDue(db *store.DB) []string {
	sets, days := evalSchedule(db)
	if len(sets) == 0 {
		return nil
	}
	limit := int64(days) * 24 * 3600 * 1000
	var due []string
	seen := map[string]bool{}
	for _, set := range sets {
		info, err := os.Stat(set)
		if err != nil {
			continue // 集没了（被删/搬走）不算到期：假装跑一遍只会产出一个 0 条的空成绩
		}
		files := []string{set}
		if info.IsDir() {
			files, err = sweepSets(set)
			if err != nil {
				continue
			}
		}
		for _, f := range files {
			if seen[f] {
				continue
			}
			seen[f] = true
			age, err := db.BenchResultAge(f)
			if err != nil {
				continue
			}
			if age < 0 || age > limit { // 从没跑过，或超过间隔
				due = append(due, f)
			}
		}
	}
	return due
}

// isDir 路径是不是目录（登记成目录 = 每周跑整个目录）。
func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// evalSchedule 读"定期评测"的登记（meta: eval_sets 数组 / eval_days，兼容老的单集 eval_set）。
//
// 为什么改成数组（2026-12-07）：登记只能放**一套**（或一个目录），于是"14 套集里常年 2 套成绩
// 过期只告警不补跑" —— 因为它们压根没被登记进去。现在一条登记能带多套，`--all <目录>` 一次登记完，
// 到期时谁过期跑谁（不是"最旧的那套过期就全跑"，那样会把刚跑过的也重跑一遍）。
func evalSchedule(db *store.DB) ([]string, int) {
	var sets []string
	if v, err := db.MetaGet("eval_sets"); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &sets)
	}
	if len(sets) == 0 {
		// 兼容老登记：单个路径（可能是目录）
		if set, _ := db.MetaGet("eval_set"); set != "" {
			sets = []string{set}
		}
	}
	if len(sets) == 0 {
		return nil, 0
	}
	days := envIntDefault("MNEMO_EVAL_DAYS", 7)
	if v, err := db.MetaGet("eval_days"); err == nil && v != "" {
		if k := strconvItoi(v); k > 0 {
			days = k
		}
	}
	return sets, days
}

// strconvItoi 极简字符串转整数（失败返回 0），避免为这一处引 strconv。
func strconvItoi(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// benchAutoLogPath 后台评测的日志（spawnSelf 的 stdout/stderr 都落这里）。
func benchAutoLogPath() string { return filepath.Join(dataRoot(), "trend", "bench-auto.log") }

// spawnSelf 起一个脱离的子进程跑自己（与维护 spawn 同一套：立刻返回、不等待）。
//
// 输出去向：以前 Stdout/Stderr 全 nil，后台评测失败只剩界面上那句"疑似失败"，
// 原因一点不剩（2026-12-08 审查）。现在一律追加写 trend/bench-auto.log，
// 调用方的提示里带上路径。
func spawnSelf(args ...string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.SysProcAttr = detachedProcAttr()
	var logFile *os.File
	if p := benchAutoLogPath(); p != "" {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
			if f, ferr := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); ferr == nil {
				logFile = f
				fmt.Fprintf(f, "\n=== %s mnemo %s ===\n", time.Now().Format("2006-01-02T15:04:05"), strings.Join(args, " "))
				cmd.Stdout, cmd.Stderr = f, f
			}
		}
	}
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		return false
	}
	if logFile != nil {
		logFile.Close() // 子进程已拿到自己的句柄
	}
	go func() { _ = cmd.Wait() }()
	return true
}

// promoteNotesByFeedback 用反馈日志给 provisional 笔记"转正"。
//
// 阈值（默认 3 次命中）来自一个朴素的推论：provisional 的权重是满权重的一半，
// 它能进注入的前几条，说明它在真问题上赢了事件路 —— 三次之后就没什么可疑的了。
// `MNEMO_NOTE_PROMOTE=0` 关掉。
func promoteNotesByFeedback(db *store.DB) (int, error) {
	if envIntDefault("MNEMO_NOTE_PROMOTE", 3) == 0 {
		return 0, nil
	}
	threshold := envIntDefault("MNEMO_NOTE_PROMOTE", 3)
	// 看 30 天：比维护间隔长得多，避免"这半小时没被问到"就永远升不上去。
	hits, err := db.NoteHits(time.Now().Add(-30 * 24 * time.Hour).UnixMilli())
	if err != nil || len(hits) == 0 {
		return 0, err
	}
	return db.PromoteNotes(hits, threshold)
}

// envIntDefault 读一个整数环境变量（没有/不是数字就用默认）。
func envIntDefault(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// autoProposeNotes 维护里的笔记候选：零模型抽取 + 三档定级，只看上次维护之后的事件。
//
// 返回新写入的条数。任何失败都不该打断维护（笔记是增强，不是依赖）。
func autoProposeNotes(db *store.DB) (int, error) {
	since := maint.LastRun(db)
	// 限额跟着"待审积压"走：没积压就多抽（一次 20 条，与 CLI 默认一致），
	// 积压多了就收敛到 4 条 —— 抽取本身不贵，贵的是没人审。
	// 为什么不是固定值：固定 8 条时，一天两次维护 ≈ 16 条新增，而人工一周末审一次，
	// 于是 provisional 永远堆在 15 条以上（2026-11-27 实测）。
	backlog, _ := db.NotesPendingCount()
	q := noteProposeLimit(backlog)
	limit, perSession := q.limit, q.perSession
	cands, err := extract.Scan(db, extract.Opt{
		Since: since, Limit: limit, MaxPerSession: perSession,
	})
	if err != nil || len(cands) == 0 {
		return 0, err
	}
	ids, err := writePending(db, cands)
	return len(ids), err
}

// noteProposeQuota 一轮维护的抽取配额。
type noteProposeQuota struct{ limit, perSession int }

// noteProposeLimit 待审积压 → 本轮抽多少条。
func noteProposeLimit(backlog int) noteProposeQuota {
	switch {
	case backlog >= 20:
		return noteProposeQuota{limit: 4, perSession: 1}
	case backlog >= 10:
		return noteProposeQuota{limit: 10, perSession: 1}
	default:
		return noteProposeQuota{limit: 20, perSession: 2}
	}
}

// incrementalDocVectors 文档段向量的增量（A2）：只补改过/新增的文件，每轮限量。
//
// 与 incrementalVectors（会话向量）分开：两者判据不同（会话按"有没有新事件"，
// 文档按 docs.mtime+bytes 水位），失败互不牵连 —— 文档向量挂了不该拖住会话侧。
func incrementalDocVectors(ctx context.Context, db *store.DB, limit int) (int, error) {
	// 开关关着就别建向量：用户说"这条不要"的最直接含义就是别再花 embedding 调用
	if !docVectorOn(db) {
		return 0, nil
	}
	cfg := retrieve.ResolveEmbed(db)
	if !cfg.Configured() {
		return 0, nil
	}
	if cfg.Remote() && cfg.Key == "" {
		return 0, fmt.Errorf("线上 embedding 缺 key（export %s=…）", cfg.KeyEnv)
	}
	client := vector.New(cfg.URL, cfg.Model, 120*time.Second).WithKey(cfg.Key)
	res, err := docs.BuildVectors(ctx, db, client, docs.BuildOpt{Batch: 16, Limit: limit})
	if err != nil {
		return 0, err
	}
	return res.Docs, nil
}

// incrementalVectors 维护里的向量增量：只补"缺向量/模型变了/有新事件"的会话，每轮限量。
//
// 为什么限量：embedding 是唯一花钱的步骤，而维护是"用 agent 时顺带跑"的 ——
// 一次补 30 个会话（本机约几秒、线上几毛），剩下的下一轮继续，永远不会让某一轮
// 突然变成几分钟。base 档 / 没配 embedding 时直接返回 0（绝不偷偷调模型）。
func incrementalVectors(ctx context.Context, db *store.DB, limit int) (int, error) {
	if !tier.Usable(db, "vector-build") {
		return 0, nil
	}
	cfg := retrieve.ResolveEmbed(db)
	if !cfg.Configured() {
		return 0, nil
	}
	if cfg.Remote() && cfg.Key == "" {
		return 0, fmt.Errorf("线上 embedding 缺 key（export %s=…）", cfg.KeyEnv)
	}
	ids, err := db.SessionsNeedingVectors(cfg.Model, limit)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	client := vector.New(cfg.URL, cfg.Model, 120*time.Second).WithKey(cfg.Key)
	res, err := buildSessionVectors(ctx, db, client, 16, 0, len(ids), ids, nil)
	if err != nil {
		return 0, err
	}
	return res.Kept, nil
}
