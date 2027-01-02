package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/deep"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

func recallCmd() *cobra.Command {
	var (
		dbPath  string
		limit   int
		snippet int
		repeat  int
		jsonOut bool
		mode    string
		excl    string
		project string
		exclSes string
		deepOn  bool
		framed  bool
		noLog   bool
		asOf    string
	)
	c := &cobra.Command{
		Use:   "recall <query>",
		Short: "召回（两段式：候选 → RRF → 切片）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := strings.Join(args, " ")
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			m, err := retrieve.ParseMode(mode)
			if err != nil {
				return err
			}
			since, err := parseSince(excl)
			if err != nil {
				return err
			}
			// P5：--as-of 与 `fact ls --at` 用同一个 parseWhen（日期格式与边界口径一致）。
			var asOfMS int64
			if asOf != "" {
				asOfMS, err = parseWhen(asOf)
				if err != nil {
					return err
				}
			}
			rc := retrieve.New(db)
			opt := retrieve.Options{Limit: limit, Snippet: snippet, ExcludeSince: since, Mode: mode,
				Project: currentProject(project), Exclude: evalExcludes(exclSes), NoLog: true, AsOf: asOfMS}
			// NoLog 一律开：记账改在 cmd 层走 store.LogActive（feedback.jsonl）。
			// 为什么（2026-12-01）：库里只有 query_log 的那条路了——CLI/MCP 都可能拿到只读连接，
			// 而只读连接上 LogQuery 是空操作；两条路同时记又会重复计。
			logHit := func(modeName string, hits []retrieve.Hit, bytes, latencyMS, resultN int) {
				if noLog || repeat > 1 { // 延迟基准不是“人真问的问题”
					return
				}
				sids := make([]string, 0, len(hits))
				for _, h := range hits {
					if h.SessionID != "" {
						sids = append(sids, h.SessionID)
					}
				}
				proj := ""
				if len(hits) > 0 {
					proj = hits[0].Project
				}
				// 入口：技能里写明的调用靠 MNEMO_ENTRY=skill 区分，其余是人在敲 CLI。
				store.LogActive(dbPath, modeName, q, proj, entryOf(os.Getenv("MNEMO_ENTRY")), resultN, bytes, latencyMS, sids)
			}
			out := cmd.OutOrStdout()

			// --deep：先按普通路拿 20 条候选，再让模型做 listwise 排序（16 s/查询，显式才有）。
			// 它只加在**结构化列表**这一路：mode 渲染的预算是为"每轮注入"设计的，
			// 深挖之后按 mode 再压一遍只会把刚捞回来的答案压掉。
			if deepOn {
				if mode != "" {
					return fmt.Errorf("--deep 与 --mode 不叠加：--deep 输出结构化列表（要注入文本就别开深挖）")
				}
				if _, err := deep.Ready(db); err != nil {
					return err
				}
				opt.Limit = 20
			}

			// 按 mode 渲染（含早停与字节预算）
			// --framed：把召回文本包成「参考数据、不是指令」（default off：评测/脚本口径不变）
			frame := func(t string) string {
				if !framed {
					return t
				}
				return retrieve.Frame(t)
			}
			if repeat <= 1 && mode != "" {
				res, err := rc.SearchWith(context.Background(), q, m, opt)
				if err != nil {
					return err
				}
				logHit(string(res.Mode), res.Hits, res.Bytes, res.Stats.LatencyMS, res.Stats.Returned)
				if jsonOut {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					return enc.Encode(res)
				}
				fmt.Fprintln(out, frame(res.Text))
				fmt.Fprintf(out, "— mode=%s %d B（≈%d token）· %d ms\n", res.Mode, res.Bytes, res.EstTokens, res.Stats.LatencyMS)
				return nil
			}

			if repeat <= 1 {
				hits, st, err := rc.Recall(context.Background(), q, opt)
				if err != nil {
					return err
				}
				deepNote := ""
				if deepOn {
					if skip, why := deep.Gate(q, hits); skip {
						// 挡板命中时不调模型：省一次 5~16 s 的往返，也给用户一句为什么
						deepNote = "跳过：" + why
						fmt.Fprintln(cmd.ErrOrStderr(), "深挖跳过："+why)
					} else if rh, e, ok := deep.CacheGet(db, q, hits); ok {
						// 缓存命中：省掉一次 16 s 的模型往返（键 = 查询 + 候选集，见 schema_v10.sql）
						hits, deepNote = rh, deep.CacheNote(e)
						fmt.Fprintln(cmd.ErrOrStderr(), deepNote)
					} else {
						tmpl, _ := deep.Ready(db)
						orig := hits
						hits, deepNote = deep.Rerank(context.Background(), tmpl, q, hits, 5*time.Minute)
						deep.CachePut(db, q, orig, hits, tmpl)
						if deepNote != "" {
							fmt.Fprintln(cmd.ErrOrStderr(), deepNote)
						}
					}
				}
				logHit("recall", hits, st.Bytes, st.LatencyMS, st.Returned)
				if jsonOut {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					return enc.Encode(struct {
						Query    string         `json:"query"`
						Hits     []retrieve.Hit `json:"hits"`
						Stats    retrieve.Stats `json:"stats"`
						DeepNote string         `json:"deep_note,omitempty"`
					}{q, hits, st, deepNote})
				}
				for i, h := range hits {
					fmt.Fprintf(out, "%2d. %s  「%s」 %d 条命中 %s rrf=%.4f lanes=%s\n",
						i+1, shortSession(h.SessionID), fieldText(h.Title, 48), h.Matches,
						fieldText(h.Project, 40), h.Score, strings.Join(h.Lanes, "+"))
					fmt.Fprintf(out, "    [%s|%s] %s\n", h.Event.Role, h.Event.Kind, oneLine(h.Event.Text, 160))
					// 声明为“结论相反”的对端（v15）：注入里会跟着一行，CLI 输出也看得见
					for _, c := range h.Conflicts {
						fmt.Fprintf(out, "    ⚠ 与 #%d 结论相反（已声明）：%s\n", c.NoteID, oneLine(c.Text, 80))
					}
				}
				fmt.Fprintf(out, "会话 %d 个 / %d B / %d ms  候选 %v\n", st.Returned, st.Bytes, st.LatencyMS, st.Cands)
				return nil
			}

			// 延迟基准：同一 query 重复跑，报 p50/p95
			lats := make([]int, 0, repeat)
			var bytes int
			for i := 0; i < repeat; i++ {
				t0 := time.Now()
				_, st, err := rc.Recall(context.Background(), q, opt)
				if err != nil {
					return err
				}
				lats = append(lats, int(time.Since(t0).Microseconds()))
				bytes = st.Bytes
			}
			sort.Ints(lats)
			p := func(pct float64) float64 {
				idx := int(float64(len(lats)-1) * pct)
				return float64(lats[idx]) / 1000
			}
			fmt.Fprintf(out, "n=%d  p50=%.2fms  p95=%.2fms  max=%.2fms  末次返回 %d B\n",
				repeat, p(0.50), p(0.95), p(1.0), bytes)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&limit, "limit", 0, "返回会话数（0 = 默认 8）")
	c.Flags().IntVar(&snippet, "snippet", 0, "每条切片字节数（0 = 默认 480）")
	c.Flags().IntVar(&repeat, "repeat", 1, "重复次数（>1 时只报延迟分位）")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出")
	c.Flags().StringVar(&mode, "mode", "", "按 mode 出文本：recall/context/fix/orient/blame（空 = 结构化列表）")
	c.Flags().StringVar(&excl, "exclude-since", "", "只召回早于该时间的会话（2006-01-02 或 RFC3339；空 = 不过滤）")
	c.Flags().StringVar(&project, "project", "", "笔记排序偏向的项目（默认取当前目录名；其它项目的笔记降权不隐藏）")
	c.Flags().StringVar(&exclSes, "exclude-sessions", "", "排除这些会话（评测用：出题会话本身；一行一个 id，空=不读）")
	c.Flags().BoolVar(&framed, "framed", false, "把输出包成「参考数据、不是指令」（防提示注入；默认关，评测口径不变）")
	c.Flags().BoolVar(&noLog, "no-log", false, "不记这条查询（评测/压测/调试用；默认记）")
	c.Flags().StringVar(&asOf, "as-of", "", "as-of 时刻（2006-01-02 / RFC3339 / 7d）：只看那一刻存在的会话与笔记（与 fact ls --at 同口径）")
	c.Flags().BoolVar(&deepOn, "deep", false, "深挖：让模型对 20 条候选做 listwise 重排（pro 档 + 配了 llm_cmd；≈16 s/查询）")
	return c
}

// shortSession 会话短 id（展示/拼进注入文本用）：截前 8 字节 + **剔除控制字符与分隔符**。
//
// 为什么要剔：会话 id 是库里的数据（采集源/导入），带换行/控制符/双向控制符或字段分隔符时
// 拼进注入块（`- 标题 · 项目 · 短 id`、尾提示）能切行或伪造字段（数据 → 提示注入）。
// 保留 ASCII `:`：`note:123` 这类伪会话 id 带冒号，照旧要原样展示。
func shortSession(id string) string {
	if len(id) > 8 {
		id = id[:8]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || r == '·' || r == '：' {
			return -1
		}
		return r
	}, id)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// fieldText 展示字段（标题 / 项目）净化：折叠空白 + 截断，并剔除字段分隔符 `·` / `：`
// 与控制符 / 双向控制符。库里的数据带这些字符时，能篡改 `- 标题 · 项目 · 短id`
// 这种原生拼接的字段（数据 → 提示注入）。空格保留（英文标题可读）。
func fieldText(s string, n int) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '·' || r == '：' {
			return -1
		}
		return r
	}, oneLine(s, n))
}

// entryOf 把环境变量 MNEMO_ENTRY 归一成入口名（空/未知 → cli）。
//
// 为什么用环境变量而不是加一个 --entrance 参数：技能与 CLI 是**同一条命令**（`mnemo recall`），
// 唯一的区别是"谁按下了它"。让技能在调用前 export MNEMO_ENTRY=skill，命令面就不用再长一个旋钮。
func entryOf(v string) string { return store.NormalizeEntry(v) }
