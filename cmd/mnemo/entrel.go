package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 关系层两段式（B2，方案 §3.5）：导出素材 → 外部批处理 → 回写校验。
//
// 为什么坚持两段式而不是让 mnemo 自己调模型：base 档零模型的承诺、以及"批量/离线/可等"
// 的活本来就该走免费通道（见 free-lane）。mnemo 自己只做两件事：拼素材、校验回执。
//
// 四条硬规矩（都是有代价的）：
//  1. **每条关系必带 evidence**（本会话的 event id）—— 没证据的边会让人以为"当初就是这么定的"；
//  2. 两端必须是**本会话提到过**的实体，且项目集合相交 —— 否则一条边把两个项目接起来；
//  3. 类型是闭集 4 类，且能按类关掉（`MNEMO_REL_TYPES`）；
//  4. 假批处理必须**明确失败**：回执覆盖不到导出会话时要报错，不能静默"成功但没有数据"。

func entRelCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "rel",
		Short: "关系层（B2）：导出素材 / 回写校验 / 账面（过判定门才默认开）",
	}
	c.AddCommand(entRelExportCmd(), entRelImportCmd(), entRelStatsCmd(), entRelSampleCmd())
	return c
}

func entRelExportCmd() *cobra.Command {
	var dbPath, outPath, session string
	var limit, minEvents, maxEntities int
	var redo bool
	var material string
	c := &cobra.Command{
		Use:   "export",
		Short: "导出待抽关系的会话素材（JSONL：{\"id\",\"payload\"}）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var sids []string
			if material == "pairs" {
				// 候选对模式：先算候选，只有真有候选的会话才导出（否则每轮白跑一堆空会话）
				cands, err := db.RelCandidateSessions(minEvents, 0)
				if err != nil {
					return err
				}
				var withCand []string
				for sid := range cands {
					if session == "" || strings.HasPrefix(sid, session) {
						withCand = append(withCand, sid)
					}
				}
				sort.Strings(withCand)
				sids = withCand
				if limit > 0 && len(sids) > limit {
					sids = sids[:limit]
				}
			} else if session != "" {
				sid, err := resolveSession(db, session)
				if err != nil {
					return err
				}
				sids = []string{sid}
			} else if redo {
				// --redo：不理会水位，所有有卡会话重新导出（换模型/换实体规则后重跑对照都要它）
				all, err := db.SessionsWithCards(minEvents, 0)
				if err != nil {
					return err
				}
				sids = all
			} else {
				// 这里**不要**把 limit 传给选择器：没有素材的会话会被跳过，
				// 传了就等于"先截 60 个再筛"，实测只能导出 42 个（其余的都没有 ≥2 个实体）。
				all, err := db.SessionsNeedingRelations(minEvents, 0)
				if err != nil {
					return err
				}
				sids = all
			}
			if len(sids) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "没有待抽关系的会话（先 mnemo card build；重抽加 --redo）")
				return nil
			}
			f, err := os.Create(outPath)
			if err != nil {
				return err
			}
			defer f.Close()
			bw := bufio.NewWriter(f)
			enc := json.NewEncoder(bw)
			n := 0
			for _, sid := range sids {
				if limit > 0 && n >= limit {
					break
				}
				payload, err := relPayload(db, sid, maxEntities, material)
				if err != nil || payload == "" {
					continue // 没卡/没实体：这个会话没素材，跳过而不是整批失败
				}
				line := map[string]any{"id": sid, "payload": payload}
				// 候选对模式：把 序号 → (from,to,evidence) 一起写进导出文件。
				// 导入侧靠它把模型回的序号映射成真实实体与出处 —— 模型不碰 id，就编不出来。
				if material == "pairs" {
					cs, _ := db.RelCandidates(sid)
					arr := make([][3]int64, 0, len(cs))
					for _, c := range cs {
						arr = append(arr, [3]int64{c.From, c.To, c.Ev})
					}
					line["pairs"] = arr
				}
				if err := enc.Encode(line); err != nil {
					return err
				}
				n++
			}
			if err := bw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已导出 %d 个会话的关系素材 → %s\n", n, outPath)
			fmt.Fprintf(cmd.OutOrStdout(),
				"下一步：批处理（每行 {\"id\",\"payload\"} → 回 {\"id\",\"out\"}，out 是 {\"relations\":[…] }）\n"+
					"        mnemo ent rel import --in <结果> --from %s\n", outPath)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&outPath, "out", "", "导出到 JSONL（必填）")
	f.StringVar(&session, "session", "", "只处理这一个会话（8 位前缀）")
	f.IntVar(&limit, "limit", 0, "最多导出多少个会话（0 = 全部）")
	f.IntVar(&minEvents, "min-events", 20, "只处理事件数 ≥N 的会话")
	f.IntVar(&maxEntities, "max-entities", 24, "每个会话最多列多少个实体（payload ≤2 KB）")
	f.BoolVar(&redo, "redo", false, "连已抽过的会话也重导（换提示词/换模型后手工重跑）")
	f.StringVar(&material, "material", "card", "素材来源：card（卡摘要，默认）| conclusions（本会话的结论集，见实测记录 §111.7）")
	return c
}

// relPayloadPrompt 关系抽取的提示词（素材插在 %s 处）。
//
// 与事实层同一个风格：**只输出一行 JSON**、闭集、必带 evidence、没有就空数组。
// "没有就返回空数组"这句必须写：不写的话模型会把"看着像有关系"的东西全编出来 ——
// 判定门要测的是精度，而被诱导的召回会把精度做废。
const relPayloadPrompt = `你在维护一个本地记忆库的「关系层」。素材是**一个会话**的卡片，以及它在库里被提到过的实体（带 id）。

任务：抽出实体之间的**带类型关系**，最多 4 条；没有就返回空数组。

输出（**只输出这一行 JSON**，不要别的文字）：
{"relations":[{"from":17,"to":41,"type":"runs_on","evidence":123456}]}

四种类型（闭集，只能选这四类）：
- depends_on：from 依赖 to（包/服务/脚本/配置的依赖关系）
- replaced_by：from 被 to 取代（换了模型、换了端口、换了方案、迁移）
- runs_on：from 运行在 to 上（服务跑在某端口 / 某机器 / 某模型 / 某运行时）
- caused_by：from 的原因是 to（这个报错/这个问题由某个改动或配置引起）

规则：
1. from/to 必须是素材实体列表里的 id，**不许新造**，两端都必须是本会话出现过的；
2. evidence 必须是素材候选句里的出处编号（#后面那串），只能引用本会话；
3. 只有素材里有明确表述时才算（"可能""大概""也许"不算）；拿不准就不要输出；
4. 同一对实体同一种关系只写一条；一个会话最多 4 条；
5. type 只能取上面四个值。

素材：
%s

本会话提到过的实体（方括号里是 id，from/to 只能填这些）：
%s`

// relPayloadPromptConclusions ①-c 的提示词：素材换成**结论集**（事实），每条带出处编号。
//
// 与卡片版的差别只有两处：素材是"一句话结论"而不是摘要，且出处编号挂在结论行上
// （模型必须引用其中之一）。其余（闭集 4 类、必带 evidence、没有就空数组）一个字不改 ——
// 这样对照组才干净：只换了素材，没换任务定义。
const relPayloadPromptConclusions = `你在维护一个本地记忆库的「关系层」。素材是**一个会话里的结论**（一条条事实，每行带出处编号），以及它在库里被提到过的实体（带 id）。

任务：抽出实体之间的**带类型关系**，最多 6 条；没有就返回空数组。

输出（**只输出这一行 JSON**，不要别的文字）：
{"relations":[{"from":17,"to":41,"type":"runs_on","evidence":123456}]}

四种类型（闭集，只能选这四类）：
- depends_on：from 依赖 to（包/服务/脚本/配置的依赖关系）
- replaced_by：from 被 to 取代（换了模型、换了端口、换了方案、迁移、改名）
- runs_on：from 运行在 to 上（服务跑在某端口 / 某机器 / 某模型 / 某运行时）
- caused_by：from 的原因是 to（这个报错/这个问题由某个改动或配置引起）

规则：
1. from/to 必须是素材实体列表里的 id，**不许新造**，两端都必须是本会话出现过的；
2. evidence 必须是上面某条结论后面的出处编号（ev: 后面那串），只能引用本会话；
3. 只有结论里明确表述时才输出（"可能""大概""也许"不算）；拿不准就不要输出；
4. 同一对实体同一种关系只写一条；一个会话最多 6 条；
5. type 只能取上面四个值。

素材（本会话的结论，ev: 后面是出处编号）：
%s

本会话提到过的实体（方括号里是 id，from/to 只能填这些）：
%s`

// relPayloadPromptPairs 方案 1 的提示词：**只做四选一或 none**。
//
// 与"自由抽关系"的区别只有一处、但很关键：**候选对是我们算好的**（同句 + 含关系谓词 + 两端都是
// 库里已有实体 + 句子能在 events 里找到原文）。模型不找边、不给出处，只判类型 ——
// 于是"编造一对不存在的实体""引用不属于本会话的 event"这两个错类**在结构上消失**。
const relPayloadPromptPairs = `你在维护一个本地记忆库的「关系层」。下面给你**已经算好的候选实体对**，每对都带一句原文。
你只做一件事：给每对判一个关系类型；判不出来就**不输出它**（不要勉强）。

输出（**只输出这一行 JSON**，不要别的文字）：
{"types":[{"pair":1,"type":"depends_on"},{"pair":3,"type":"runs_on"}]}

四种类型（闭集）：
- depends_on：前者依赖后者（包/服务/脚本/配置的依赖）
- replaced_by：前者被后者取代（换模型、换端口、换方案、迁移、改名）
- runs_on：前者运行在后者上（服务跑在某端口/某机器/某模型/某运行时）
- caused_by：前者的原因是后者（报错/问题由某个改动或配置引起）

规则：
1. 只能输出候选对里出现过的序号，**不许新造**；一对最多给一个类型；
2. 只有那句原文**明确表达**了这种关系才算；"可能""相关""同一个会话里提到"都不算；
3. 拿不准就跳过（空数组也完全可以）；
4. type 只能取上面四个值。

素材（候选对；每行：序号 · 实体A ⇄ 实体B · 原文）：
%s`

// relPayload 拼一个会话的素材（≤2 KB 量级）：卡 + 实体表 + 带出处编号的候选句。
func relPayload(db *store.DB, sid string, maxEntities int, material string) (string, error) {
	briefs, err := db.SessionRelEntities(sid, maxEntities)
	if err != nil || len(briefs) < 2 {
		// 少于两个实体不存在"关系"，别浪费一次调用
		return "", nil
	}
	var eb strings.Builder
	for _, b := range briefs {
		fmt.Fprintf(&eb, "- [%d] %s %s · 提了 %d 次\n", b.ID, b.Kind, oneLine(b.Key, 60), b.N)
	}
	if material == "pairs" {
		// 候选对模式：素材是"算好的对 + 原文"，模型只做四选一（见 relPayloadPromptPairs）。
		cs, err := db.RelCandidates(sid)
		if err != nil || len(cs) == 0 {
			return "", nil
		}
		var mb strings.Builder
		for i, c := range cs {
			fmt.Fprintf(&mb, "%d · %s(%s) ⇄ %s(%s) · %s\n", i+1, oneLine(c.FromKey, 40), c.FromKind,
				oneLine(c.ToKey, 40), c.ToKind, oneLine(c.Sentence, 120))
		}
		return fmt.Sprintf(relPayloadPromptPairs, mb.String()), nil
	}
	if material == "conclusions" {
		cons, err := db.SessionConclusions(sid, 12)
		if err != nil || len(cons) < 2 {
			return "", nil // 结论太少也不值得花一次调用（一条结论连不出关系）
		}
		var mb strings.Builder
		for _, c := range cons {
			ev := "-"
			if len(c.Events) > 0 {
				ev = fmt.Sprint(c.Events[0])
			}
			fmt.Fprintf(&mb, "- %s：%s （ev:%s）\n", oneLine(c.Subject, 24), oneLine(c.Claim, 120), ev)
		}
		return fmt.Sprintf(relPayloadPromptConclusions, mb.String(), eb.String()), nil
	}
	card, err := db.CardBySessionID(sid)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(relPayloadPrompt, factMaterial(db, card), eb.String()), nil
}

// relOutRow 模型回写的一行（{"id"|"i", "out", "ok"}）。
type relOutRow struct {
	ID  string `json:"id"`
	I   *int   `json:"i"`
	Out string `json:"out"`
	OK  *bool  `json:"ok"`
}

// relReply 模型输出的 JSON。
type relReply struct {
	Relations []store.LLMRelRow `json:"relations"`
}

// relImportStats 一次回写的总账。
type relImportStats struct {
	Sessions   int // 有回执的会话数
	Missing    int // 导出里有、回执里没有的会话数（假批处理的主要信号）
	Accepted   int
	Rejected   int
	PerReason  map[string]int
	PerKind    map[string]int
	ParseError int
}

func entRelImportCmd() *cobra.Command {
	var dbPath, inPath string
	var allowMissing int
	var replace bool
	c := &cobra.Command{
		Use:   "import",
		Short: "回写模型抽的关系（五类拒收一次过；假批处理会明确失败）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := requireTierFor(db, "rel-extract"); err != nil {
				return err
			}
			enabled, err := store.RelTypesFromEnvList(os.Getenv("MNEMO_REL_TYPES"))
			if err != nil {
				return err
			}
			from := fromPathOf(cmd)
			if from == "" {
				return fmt.Errorf("还需要 --from <导出文件>：用它判定\"少处理了哪些会话\"（假批处理的唯一信号）")
			}
			exportSids, err := readExportSessionIDs(from)
			if err != nil {
				return err
			}
			exportPairs, err := readExportPairs(from)
			if err != nil {
				return err
			}
			st, err := importRelations(db, inPath, exportSids, exportPairs, enabled, replace)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "回执 %d 个会话 · 接受 %d 条 / 拒收 %d 条", st.Sessions, st.Accepted, st.Rejected)
			if len(st.PerReason) > 0 {
				var parts []string
				for _, k := range sortedKeys(st.PerReason) {
					parts = append(parts, fmt.Sprintf("%s %d", k, st.PerReason[k]))
				}
				fmt.Fprintf(out, "（%s）", strings.Join(parts, " · "))
			}
			fmt.Fprintln(out)
			if len(st.PerKind) > 0 {
				var parts []string
				for _, k := range sortedKeys(st.PerKind) {
					parts = append(parts, fmt.Sprintf("%s %d", k, st.PerKind[k]))
				}
				fmt.Fprintf(out, "按类型：%s\n", strings.Join(parts, " · "))
			}
			// 假批处理必须明确失败（§95 的教训：报假成功的脚本会把所有失败伪装成"模型不听话"）
			if st.Missing > allowMissing && len(exportSids) > 0 {
				return fmt.Errorf("回执缺了 %d/%d 个会话（导出里有、结果里没有）：批处理没真正处理它们 —— "+
					"检查脚本是否「报了成功却没写 out」，或加 --allow-missing 放宽",
					st.Missing, len(exportSids))
			}
			if st.Sessions == 0 {
				return fmt.Errorf("结果文件里没有任何可解析的回执（%s）：批处理没有按 {\"id\",\"out\"} 的契约输出", inPath)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&inPath, "in", "", "批处理结果（JSONL）")
	f.String("from", "", "导出文件（用它判定「少处理了哪些会话」）")
	f.IntVar(&allowMissing, "allow-missing", 0, "容忍多少个会话没有回执（默认 0 = 一个都不许缺）")
	f.BoolVar(&replace, "replace", false, "先删掉这批会话已有的模型边（换模型重抽对照时用，避免新旧混在一起）")
	_ = c.MarkFlagRequired("in")
	return c
}

// importRelations 逐行校验回写：解析 → 拒收计数 → 写库 → 推进水位。
//
// 水位只对"有回执"的会话推进：没回执的会话留在待处理里，下一轮自然重挑
// （与事实层同一套队列纪律；推进未处理的会话会让它永远丢失）。
func importRelations(db *store.DB, path string, exportSids []string,
	exportPairs map[string][][3]int64, enabled map[string]bool, replace bool) (relImportStats, error) {
	st := relImportStats{PerReason: map[string]int{}, PerKind: map[string]int{}}
	f, err := os.Open(path)
	if err != nil {
		return st, err
	}
	defer f.Close()
	done := map[string]bool{}
	var doneSids []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row relOutRow
		if json.Unmarshal([]byte(line), &row) != nil {
			st.ParseError++
			continue
		}
		if row.OK != nil && !*row.OK {
			st.ParseError++
			continue
		}
		sid := row.ID
		if sid == "" && row.I != nil && *row.I >= 0 && *row.I < len(exportSids) {
			sid = exportSids[*row.I]
		}
		if sid == "" {
			st.ParseError++
			continue
		}
		if done[sid] {
			continue
		}
		card, err := db.CardBySessionID(sid)
		if err != nil {
			st.ParseError++ // 会话/卡没了
			continue
		}
		// 两种回执形态：候选对（{"types":[{pair,type}]}）与自由抽取（{"relations":[…] }）。
		// 候选对模式的 id/evidence 由导出文件给，这里只补类型。
		rows, isPairs := parsePairTypes(row.Out)
		if !isPairs {
			var ok bool
			rows, ok = parseRelOut(row.Out)
			if !ok {
				st.ParseError++
				continue
			}
		} else {
			binding := exportPairs[sid]
			if len(binding) == 0 {
				st.ParseError++ // 导出文件里没有这个会话的候选对：回执对不上号
				continue
			}
			mapped := make([]store.LLMRelRow, 0, len(rows))
			for _, r := range rows {
				if r.Pair < 1 || r.Pair > len(binding) {
					st.PerReason[store.RejBadEntity]++ // 序号越界 = 模型自己造的
					continue
				}
				b := binding[r.Pair-1]
				mapped = append(mapped, store.LLMRelRow{
					From: b[0], To: b[1], Evidence: b[2], Type: r.Type,
				})
			}
			rows = mapped
		}
		st.Sessions++
		if replace {
			if _, err := db.W().Exec(`DELETE FROM relations WHERE source='llm' AND session_id = ?1`, sid); err != nil {
				return st, err
			}
		}
		done[sid] = true
		doneSids = append(doneSids, sid)
		one, err := db.ApplyLLMRelations(store.LLMRelInput{
			SessionID: sid, Project: cardProject(card), Rows: rows, EnabledTypes: enabled,
		})
		if err != nil {
			return st, err
		}
		st.Accepted += one.Accepted
		st.Rejected += one.RejectedN()
		for k, v := range one.Rejected {
			st.PerReason[k] += v
		}
		for _, r := range rows {
			if _, bad := one.Rejected[store.RejBadType]; bad {
				continue
			}
			st.PerKind[strings.ToLower(r.Type)]++
		}
	}
	if err := sc.Err(); err != nil {
		return st, err
	}
	// 缺回执的会话（假批处理信号）
	for _, sid := range exportSids {
		if !done[sid] {
			st.Missing++
		}
	}
	if len(doneSids) > 0 {
		if err := db.MarkSessionsRelRun(doneSids, time.Now().UnixMilli()); err != nil {
			return st, err
		}
	}
	return st, nil
}

// pairTypesReply 候选对模式的回执。
type pairTypesReply struct {
	Types []struct {
		Pair int    `json:"pair"`
		Type string `json:"type"`
	} `json:"types"`
}

// parsePairTypes 解候选对回执；返回 nil,false 表示"不是这种形态"。
func parsePairTypes(text string) ([]store.LLMRelRow, bool) {
	s := strings.TrimSpace(text)
	if i := strings.Index(s, "{"); i >= 0 {
		s = s[i:]
	}
	if j := strings.LastIndex(s, "}"); j >= 0 {
		s = s[:j+1]
	}
	var rep pairTypesReply
	if err := json.Unmarshal([]byte(s), &rep); err != nil || rep.Types == nil {
		return nil, false
	}
	rows := make([]store.LLMRelRow, 0, len(rep.Types))
	for _, t := range rep.Types {
		rows = append(rows, store.LLMRelRow{Pair: t.Pair, Type: t.Type})
	}
	return rows, true
}

// readExportPairs 读导出文件里的 序号 → (from,to,evidence)（候选对模式才有）。
func readExportPairs(path string) (map[string][][3]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string][][3]int64{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		var rec struct {
			ID    string     `json:"id"`
			Pairs [][3]int64 `json:"pairs"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.ID == "" || len(rec.Pairs) == 0 {
			continue
		}
		out[rec.ID] = rec.Pairs
	}
	return out, sc.Err()
}

// parseRelOut 把模型的回执解成关系行（容忍 ```json 围栏与前后废话）。
func parseRelOut(text string) ([]store.LLMRelRow, bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return nil, false
	}
	if i := strings.Index(s, "{"); i >= 0 {
		s = s[i:]
	}
	// 取到最后一个 } 为止（模型爱在后面补一句解释）
	if j := strings.LastIndex(s, "}"); j >= 0 {
		s = s[:j+1]
	}
	var rep relReply
	if err := json.Unmarshal([]byte(s), &rep); err != nil {
		return nil, false
	}
	return rep.Relations, true
}

func entRelStatsCmd() *cobra.Command {
	var dbPath, format string
	c := &cobra.Command{
		Use:   "stats",
		Short: "关系层账面：条数 / 类型分布 / 会话密度 / 待抽会话",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			st, err := db.LLMRelationStats()
			if err != nil {
				return err
			}
			rule, byKindRule, pairsAll, err := db.RelationStats()
			if err != nil {
				return err
			}
			pending, _ := db.SessionsNeedingRelations(20, 0)
			covered := len(db.RelationState().Sessions)
			if format == "json" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
					"llm_total": st.Total, "llm_by_kind": st.ByKind, "llm_sessions": st.Sessions,
					"llm_pairs": st.Pairs, "rule_total": rule - st.Total, "rule_by_kind": byKindRule,
					"pairs_all": pairsAll, "sessions_attempted": covered, "pending": len(pending),
					"density": density(st.Total, covered),
				})
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "模型关系 %d 条 · 出过边的会话 %d 个 · distinct 实体对 %d\n", st.Total, st.Sessions, st.Pairs)
			if st.Total > 0 {
				var parts []string
				for _, t := range store.LLMRelTypes {
					parts = append(parts, fmt.Sprintf("%s %d", t, st.ByKind[t]))
				}
				fmt.Fprintf(out, "按类型：%s\n", strings.Join(parts, " · "))
			}
			fmt.Fprintf(out, "覆盖密度：%.2f 条/会话（分母 = 抽过的 %d 个会话；判定门要 ≥0.5）\n",
				density(st.Total, covered), covered)
			fmt.Fprintf(out, "待抽会话：%d 个（有卡且事件 ≥20；mnemo ent rel export --out /tmp/rel.jsonl）\n", len(pending))
			if rule-st.Total > 0 {
				var parts []string
				for _, k := range sortedKeys(byKindRule) {
					if k == "depends_on" || k == "replaced_by" || k == "runs_on" || k == "caused_by" {
						continue
					}
					parts = append(parts, fmt.Sprintf("%s %d", k, byKindRule[k]))
				}
				fmt.Fprintf(out, "零模型边（B1.5）：%s（分母与对账基线）\n", strings.Join(parts, " · "))
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func entRelSampleCmd() *cobra.Command {
	var dbPath, outPath string
	var n int
	c := &cobra.Command{
		Use:   "sample",
		Short: "抽 n 条模型关系写成评审清单（判定门：分层精度要 150 条样本）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			rows, err := db.RelReviewSample(n)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "没有模型关系可抽（先 ent rel export / import）")
				return nil
			}
			out := cmd.OutOrStdout()
			if outPath == "" {
				for _, r := range rows {
					fmt.Fprintf(out, "%d\t%s\t%s %s → %s %s\tev=%d\t%s\n", r.ID, r.Kind,
						r.FromKind, r.FromKey, r.ToKind, r.ToKey, r.Evidence, oneLine(r.EvSnippet, 100))
				}
				fmt.Fprintf(out, "共 %d 条（用 --out 写 markdown 评审表）\n", len(rows))
				return nil
			}
			f, err := os.Create(outPath)
			if err != nil {
				return err
			}
			defer f.Close()
			bw := bufio.NewWriter(f)
			fmt.Fprintf(bw, "# 关系层抽样评审（%d 条，%s）\n\n", len(rows), time.Now().Format("2006-01-02 15:04"))
			fmt.Fprintf(bw, "每条后面标 `【对】` 或 `【错】`（错的话写一句为什么）。判据是**证据句是否真的支持这条边**，不是「看起来合理」。\n\n")
			for _, r := range rows {
				fmt.Fprintf(bw, "- [ ] `%s` %s %s → %s %s · ev %d · %s\n      - 证据：%s\n",
					r.Kind, r.FromKind, r.FromKey, r.ToKind, r.ToKey, r.Evidence, r.Project, oneLine(r.EvSnippet, 160))
			}
			if err := bw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out, "已写 %d 条到 %s\n", len(rows), outPath)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&outPath, "out", "", "写成 markdown 评审表（不给就打到 stdout）")
	c.Flags().IntVar(&n, "n", 150, "抽多少条（判定门要 ≥150）")
	return c
}

// density 条数/会话（分母 0 时返回 0，别除出 Inf 去吓人）。
func density(total, sessions int) float64 {
	if sessions <= 0 {
		return 0
	}
	return float64(total) / float64(sessions)
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
