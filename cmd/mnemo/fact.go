package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 事实层（B1）：把"这个项目现在是什么样"沉淀成一条条有出处、会被取代的事实。
//
// 与笔记的分工写在 internal/store/schema_v11.sql 顶部。这里只强调**它不进召回**：
// facts 只被 `reflect` 当证据读，一条都不参与 hit@k —— 所以换提示词、换模型、重跑，
// 都不可能改变召回数字（这也是它敢默认关、敢让人随便试的原因）。
//
// 三条硬约束（写进提示词，也在回写侧校验）：
//  1. 只用素材里的事实；
//  2. 每条必须带出处事件 id，且必须**属于这个会话**（跨会话引用 = 假记忆里最难查的一种）；
//  3. subject 是"主题键"（2~12 字的名词短语），同一个 subject 的新事实会取代旧的 ——
//     所以 subject 写宽了会把不相干的事互相取代（提示词里给了正反例）。
const factLLMPrompt = `你在维护一个本地记忆库的「事实层」。素材是**一个会话**的卡片：标题、结论段、带出处编号的候选句。

任务：把会话里的信息对到现有事实上的**四种结局**（add / update / delete / noop），最多 3 条；没有就返回空数组。

输出（**只输出这一行 JSON**，不要别的文字）：
{"ops":[{"op":"add|update|delete|noop","subject":"主题键","claim":"一句话事实","target_id":123,"event":123456}]}

四种结局怎么选：
- add：素材里出现了一个**现有事实没覆盖过**的新主题；
- update：某个现有事实的**说法变了**（同一主题、内容不同）—— 填 target_id，subject/claim 写新值；
- delete：某个现有事实**明确不再成立、而且没有新说法**（"不再用 X 了""这个方案废了"）—— 填 target_id，claim 可留空；
- noop：素材只是复述现有事实、没有新信息（只差标点或语序也算 noop）—— 空 ops 数组即可。

规则：
1. 只用素材里出现的事实，不许补充、推测、引入新事实；
2. claim 是一句话（≤80 字），写"是什么 / 要什么 / 不能用什么"这类**当前状态**。
   **禁止过程回执**：不写"已提交 / 已完成 / 已发布 / 当前版本 vX / 全绿 / 测试通过 / 本次只读审阅"——
   这类说法几天后就过期，而事实层存的是"现在定成了什么"（2026-11-29：真库 60 条抽查里有 2 条是这种）；
3. subject 是**主题键**：2~12 字的名词短语，描述"这件事属于哪一类"。
   好的 subject：「沙箱构建」「记忆库选型」「pi 注入钩子」；坏的：「问题」「配置」「它」（太宽，会把不相干的事互相取代）；
4. event 必须是素材里某条候选句的出处编号，且**只能引用本会话**；add/update/delete 都必须带；
5. 同一个主题只返回一条，不要同时 add 又 update 它；"换了说法"用 update，不要 add；
6. 素材是中文就用中文写，是英文就用英文写。

素材：
%s

与本会话最相关的同项目现有事实（方括号里是 id，update/delete 时填进 target_id）：
%s`

const (
	factLLMMaxPerSession = 3
	factClaimMaxRunes    = 100
	factSubjectMaxRunes  = 24
	factMaterialBytes    = 1800
	// factExistingFactsMax / factExistingFactsBytes 是"同项目现有事实"的预算：
	// 30 条 × 一行 ~90 字 ≈ 2.7 KB，加上素材 ~1.8 KB，单会话 payload 控制在 5 KB 内 ——
	// 免费通道（free-lane）能吞下的量级。超过就截断（按 built_at 倒序，最近的先留）。
	factExistingFactsMax   = 30
	factExistingFactsBytes = 1400
)

func factCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "fact",
		Short: "事实层：项目现在是什么样（有出处、会被取代；只进 reflect，不参与召回排名）",
	}
	c.AddCommand(factBuildCmd(), factLsCmd(), factShowCmd(), factReindexCmd(), factRmCmd(), factStatsCmd(), factIndexCmd())
	return c
}

// factPayload 一个会话的完整输入：素材 + 同项目现有事实（判重与演化用）。
//
// 现有事实必须进 payload：没有它，模型只能看见"这个会话说了什么"，看不见"库里已经记了什么"，
// 于是每次都会把老主题重新 add 一遍（事实层变成时间线里的一堆近义词）。
func factPayload(db *store.DB, sid string) (string, error) {
	card, err := db.CardBySessionID(sid)
	if err != nil {
		return "", err
	}
	material := factMaterial(db, card)
	return fmt.Sprintf(factLLMPrompt, material, factExistingFacts(db, cardProject(card), material)), nil
}

// factExistingFacts 同项目现有 active 事实里**与本会话最相关的** ≤30 条
// （一行一条：`- [id] 主题：claim`）。
//
// 为什么不是"最近 30 条"：一个跑了一年的库有几百上千条事实，按 built_at 倒序取 30 条时
// 排在前面的全是最近几次会话的结论，而本次会话真正要改的那条旧事实早就被挤出去了 ——
// 模型看不见它就只会 add，于是同一个主题在库里长出一堆互相矛盾的说法。
// （这一点是 30 组验收实测出来的：8 组"该 delete"全被判成 add/noop，原因就是目标事实没进 payload。）
//
// 没有事实时返回"（无）"而不是空串：模型看见空段落会当成"素材被截断了"，
// 然后开始编（这是实测里最贵的一类错）。
func factExistingFacts(db *store.DB, project, material string) string {
	facts, err := db.ListFacts(project, "", 5000)
	if err != nil || len(facts) == 0 {
		return "（无）"
	}
	want := bigramSet(material)
	score := make(map[int64]float64, len(facts))
	for _, f := range facts {
		score[f.ID] = overlap(want, bigramSet(f.SubjectRaw+" "+f.Claim))
	}
	// 相关度优先，同分按时间新→旧（ListFacts 已经是 built_at DESC，稳定排序保住它）。
	// 输出**不要**重排回时间序：字节预算砍的是尾部的行，重排会把最相关的那几条砍掉
	// （第一版就是这么错的：8 组"该 delete"的目标事实全被砍在 1400 字节之外）。
	sort.SliceStable(facts, func(i, j int) bool { return score[facts[i].ID] > score[facts[j].ID] })
	var b strings.Builder
	for _, f := range facts {
		fmt.Fprintf(&b, "- [%d] %s：%s\n", f.ID, oneLine(f.SubjectRaw, 24), oneLine(f.Claim, 80))
	}
	return store.TruncateUTF8(b.String(), factExistingFactsBytes)
}

// overlap want 里的 bigram 有多少比例出现在 have 里（0~1）。
func overlap(want, have map[string]struct{}) float64 {
	if len(want) == 0 {
		return 0
	}
	hit := 0
	for b := range want {
		if _, ok := have[b]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(want))
}

// factMaterial 一个会话的素材（≤1.8 KB）：卡标题、结论段、带出处的候选结论句。
func factMaterial(db *store.DB, card store.Card) string {
	var b strings.Builder
	sid := card.SessionID
	if t := strings.TrimSpace(card.Title); t != "" {
		fmt.Fprintf(&b, "标题：%s\n", oneLine(t, 120))
	}
	if p := projectName(card.Project); p != "" {
		fmt.Fprintf(&b, "项目：%s\n", p)
	}
	if d := conclusionPart(card.Digest); d != "" {
		fmt.Fprintf(&b, "结论段：%s\n", oneLine(d, 300))
	}
	cands, _ := digest.CardCandidates(db, sid)
	if len(cands) > 0 {
		b.WriteString("\n候选句（方括号里是出处编号，引用它）：\n")
		for _, s := range cands {
			fmt.Fprintf(&b, "- [%d] %s\n", s.EventID, oneLine(s.Text, 240))
		}
	}
	return store.TruncateUTF8(b.String(), factMaterialBytes)
}

func factBuildCmd() *cobra.Command {
	var dbPath, exportPath, importPath, session string
	var limit, minEvents int
	var redo bool
	c := &cobra.Command{
		Use:   "build",
		Short: "抽取事实（两段式：--export 给 llm_cmd，--import 回写）",
		Long: `两段式（mnemo 自己不发模型请求）：
  mnemo model on fact-extract
  mnemo fact build --export /tmp/facts.jsonl
  → llm_cmd 批处理（每行 {"id","payload"} → 回 {"id","out"}，out 是 {"facts":[…]} 的 JSON）→
  mnemo fact build --import /tmp/facts.out.jsonl --from /tmp/facts.jsonl

四种结局：add 新增 / update 改一条（target_id，旧条标 superseded）/
delete 判定不再成立（target_id，写 state=invalid + invalid_at，**不硬删**）/ noop 不写。
归并规则：同 (project, subject) 的新事实把旧的标 superseded（历史留着，reflect 只读 active）。
回写校验：add 要 subject+claim、update 要 claim+target_id、delete 要 target_id；
四种结局都要求 event 属于本会话；每会话最多 3 条；目标必须是同项目的 active 事实；
某主题最后一条 active **拒删**（该 update 而不是 delete）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if err := requireCap(db, "fact-extract"); err != nil {
				return err
			}
			if importPath != "" {
				_, err := importFacts(db, importPath, fromPathOf(cmd), out)
				return err
			}
			if exportPath == "" {
				return fmt.Errorf("两段式：先 `--export /tmp/facts.jsonl`，批处理跑完再 `--import /tmp/facts.out.jsonl --from /tmp/facts.jsonl`")
			}
			sids, err := factSessions(db, session, limit, minEvents, redo)
			if err != nil {
				return err
			}
			if len(sids) == 0 {
				fmt.Fprintln(out, "没有需要抽事实的会话（--min-events 调小一点，或先 mnemo card build；重抽用 --redo）")
				return nil
			}
			f, err := os.Create(exportPath)
			if err != nil {
				return err
			}
			defer f.Close()
			bw := bufio.NewWriter(f)
			enc := json.NewEncoder(bw)
			exported := 0
			for _, sid := range sids {
				payload, err := factPayload(db, sid)
				if err != nil {
					continue // 卡被删了：这个会话没素材，跳过而不是整批失败
				}
				if err := enc.Encode(map[string]any{
					"id":      sid,
					"payload": payload,
				}); err != nil {
					return err
				}
				exported++
			}
			if err := bw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out, "已导出 %d 个会话的事实素材 → %s\n", exported, exportPath)
			fmt.Fprintf(out, "下一步：llm_cmd 批处理后 mnemo fact build --import <结果> --from %s\n", exportPath)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&exportPath, "export", "", "导出素材到 JSONL")
	f.StringVar(&importPath, "import", "", "回写模型抽的事实")
	f.StringVar(&session, "session", "", "只处理这一个会话（8 位前缀）")
	f.IntVar(&limit, "limit", 0, "最多处理多少个会话（0 = 全部）")
	f.IntVar(&minEvents, "min-events", 20, "只处理事件数 ≥N 的会话（空壳会话抽不出事实）")
	f.BoolVar(&redo, "redo", false, "连已经抽过事实的会话也重抽（换提示词/换模型后手工重跑）")
	c.Flags().String("from", "", "（--import）导出文件；批处理输出是 {\"i\":序号} 时按它映射会话")
	return c
}

// fromPathOf 读 --from flag（cobra 里没绑变量，就地取）。
func fromPathOf(cmd *cobra.Command) string {
	v, _ := cmd.Flags().GetString("from")
	return v
}

// factSessions 选要抽事实的会话（有卡 + 事件够多 + 还没抽过）。
//
// 默认**跳过已经有事实的会话**：四个结局（add/update/delete/noop）的比较对象是
// "同项目现有事实"，不是"这个会话上次抽出了什么" —— 重抽同一个会话只会得到一条 noop，
// 白花一次调用。要按新提示词重抽（比如换了模型 / 改了 subject 规则）加 --redo。
func factSessions(db *store.DB, session string, limit, minEvents int, redo bool) ([]string, error) {
	if session != "" {
		sid, err := resolveSession(db, session)
		if err != nil {
			return nil, err
		}
		return []string{sid}, nil // 点名要的会话一律处理（含重抽）
	}
	all, err := db.AllSessionIDs()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, sid := range all {
		n, _, err := db.EventStatsOf(sid)
		if err != nil || n < minEvents {
			continue
		}
		if _, err := db.CardBySessionID(sid); err != nil {
			continue // 没卡就没素材
		}
		if !redo {
			if done, err := db.SessionFactsRun(sid); err != nil {
				return nil, err
			} else if done {
				continue
			}
			// 老库（v13 之前跑过、facts_at 还是 0）用"有没有事实"兜一下：
			// 否则升级后第一轮会把所有历史会话再花钱跑一遍。
			if done, err := db.SessionHasFacts(sid); err != nil {
				return nil, err
			} else if done {
				continue
			}
		}
		out = append(out, sid)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// factRow 模型回写的一行：{"op","subject","claim","target_id","event"}。
//
// op 缺省 = add：老提示词（只有 facts 数组）的批处理结果还能直接灌进来，
// 不需要重跑模型 —— 事实层换协议不该让在途的批处理文件变成垃圾。
type factRow struct {
	Op       string `json:"op"`
	Subject  string `json:"subject"`
	Claim    string `json:"claim"`
	TargetID int64  `json:"target_id"`
	Event    int64  `json:"event"`
}

// importFacts 回写模型抽的事实（四种结局一次过）。返回各结局计数。
func importFacts(db *store.DB, path, fromPath string, out io.Writer) (store.FactApplyStats, error) {
	var st store.FactApplyStats
	var receiptSamples []string
	allowReceipts := strings.TrimSpace(os.Getenv("MNEMO_ALLOW_RECEIPTS")) == "1"
	f, err := os.Open(path)
	if err != nil {
		return st, err
	}
	defer f.Close()
	exportSids, err := readExportSessionIDs(fromPath)
	if err != nil {
		return st, err
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID  string `json:"id"`
			I   *int   `json:"i"`
			Out string `json:"out"`
			OK  *bool  `json:"ok"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			st.Dropped++
			continue
		}
		if row.OK != nil && !*row.OK {
			st.Dropped++
			continue
		}
		sid := row.ID
		if sid == "" && row.I != nil && *row.I >= 0 && *row.I < len(exportSids) {
			// 批处理（free-batch）输出的是 {"i":序号}，没有会话 id —— 按导出文件的行序映射回来
			sid = exportSids[*row.I]
		}
		if sid == "" {
			st.Dropped++
			continue
		}
		if _, err := db.SessionCardInputOf(sid); err != nil {
			st.Dropped++ // 会话没了
			continue
		}
		rows, ok := parseFactOut(row.Out)
		if !ok {
			st.Dropped++
			continue
		}
		// 拿到合法回执就记"跑过了"（含 0 条的合法结局）—— 这一步是队列能往前走的关键
		if err := db.MarkSessionFactsRun(sid, 0); err != nil {
			return st, err
		}
		evIDs, err := db.EventIDsOf(sid)
		if err != nil {
			return st, err
		}
		allowed := make(map[int64]struct{}, len(evIDs))
		for _, id := range evIDs {
			allowed[id] = struct{}{}
		}
		card, _ := db.CardBySessionID(sid)
		project := cardProject(card)
		cands, _ := digest.CardCandidates(db, sid)
		// valid_at 取"出处那一刻"：晚索引老会话（回填历史）时不能带上传写时间，
		// 否则双时间轴会把三月的决定记成十一月成立
		validAt := sessionValidAt(db, sid)
		var batch []store.FactChange
		for _, fr := range rows {
			op, ok := validChange(fr, allowed)
			if !ok {
				st.Dropped++
				continue
			}
			// 过程回执（"已提交 / 本次范围 / 全绿"）不是事实：它们几天后就过期，
			// 而事实层存的是"现在定成了什么"。提示词里明令禁止，实测照样产生
			// （2026-12-07：20 个会话里大半是 subject「CLI 审查范围」这种）——
			// 提示词拦不住的东西必须在回写侧零模型再拦一道。
			if op != store.FactOpDelete && op != store.FactOpNoop && !allowReceipts && isProcessReceipt(fr.Subject, fr.Claim) {
				st.Receipts++
				if len(receiptSamples) < 3 {
					// 只报数字看不见"拦掉了什么"（2026-12-08 审查 C4）：词表里有"待办/下一步"
					// 这类会命中真实决定的词，得让人一眼判断是不是拦错了。
					receiptSamples = append(receiptSamples, oneLine(fr.Subject+"："+fr.Claim, 60))
				}
				continue
			}
			ch := store.FactChange{Project: project, Op: op, TargetID: fr.TargetID}
			if op != store.FactOpDelete && op != store.FactOpNoop {
				ch.Fact = store.Fact{
					Project:    project,
					Subject:    fr.Subject,
					SubjectRaw: fr.Subject,
					Claim:      fr.Claim,
					SessionID:  sid,
					EventIDs:   supportingEventIDs(db, sid, fr.Claim, fr.Event, cands),
					Model:      "model:llm",
					ValidAt:    validAt,
				}
			}
			batch = append(batch, ch)
			if len(batch) >= factLLMMaxPerSession {
				break
			}
		}
		if len(batch) == 0 {
			continue
		}
		one, err := db.ApplyFactChanges(batch)
		if err != nil {
			return st, err
		}
		st.Added += one.Added
		st.Updated += one.Updated
		st.Deleted += one.Deleted
		st.Noop += one.Noop
		st.Dropped += one.Dropped
		st.Rejected += one.Rejected
	}
	if err := sc.Err(); err != nil {
		return st, err
	}
	fmt.Fprintf(out, "事实层：新增 %d 条 · 更新 %d 条 · 失效 %d 条 · 无操作 %d 条 · 丢弃 %d 条 · 拒收 %d 条\n",
		st.Added, st.Updated, st.Deleted, st.Noop, st.Dropped, st.Rejected)
	if st.Rejected > 0 {
		// 拒收值得单说一句：它不是脏数据，是模型想删掉某主题唯一一条 active
		fmt.Fprintf(out, "拒收 = 想把某主题最后一条 active 删掉（会丢项目状态），已保留；这种多半该用 update\n")
	}
	if st.Dropped > 0 {
		fmt.Fprintf(out, "丢弃 = 没守模板（op/claim/target_id 缺）或出处不属于本会话\n")
	}
	if st.Receipts > 0 {
		fmt.Fprintf(out, "过程回执 %d 条已拦下（\"已提交/本次范围/全绿\" 这类几天后就过期的写法，不是事实）\n", st.Receipts)
		for _, sm := range receiptSamples {
			fmt.Fprintf(out, "  · %s\n", sm)
		}
		fmt.Fprintln(out, "  拦错了就 `MNEMO_ALLOW_RECEIPTS=1` 重跑；词表只认中文形态 —— 英文会话的回执目前拦不住（已知）")
	}
	return st, nil
}

// readExportSessionIDs 读导出文件里的会话 id 顺序（空路径 = 不支持 {"i"} 映射）。
//
// 与 readExportIDs（卡/页用 int64 id）分开：事实层的导出主键是会话字符串，
// 混用会得到一个"永远映射不上"的静默 bug。
func readExportSessionIDs(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			return nil, fmt.Errorf("导出文件坏行：%s", tailText(line, 80))
		}
		out = append(out, row.ID)
	}
	return out, sc.Err()
}

// supportingEventIDs 找出一条 claim 的**真实出处**：在素材的候选句里按 bigram 覆盖率匹配。
//
// 为什么不能只用模型标的那一个 id：实测 62 条事实里，`fact show` 打出来的"出处原文"
// 常常与 claim 说的不是同一件事 —— 模型引用的是它**写这句话时随手选的一个**候选句，
// 而 claim 概括的是另外几条。记忆系统的"带出处"如果点回去对不上，那等于没有出处。
//
// 规则：覆盖率 ≥0.5 的候选句都算出处（按覆盖率降序，最多 3 条）；
// 一条都匹配不上就退回模型标的那个（措辞差异大时仍保留可追溯性，不做丢弃 ——
// 实测低覆盖率里多数是"从笔记/文件概括来的"真事实，按阈值丢会误杀）。
func supportingEventIDs(db *store.DB, sid, claim string, modelEvent int64, cands []digest.Sentence) string {
	// 先拿素材候选句比（便宜）：多数 claim 就是它们概括来的
	if ids := topMatching(claim, sentenceRefs(cands), 3, 0.5); ids != "" {
		return ids
	}
	// 再拿整个会话的 assistant turn 比（慢一点但准）：CardCandidates 只看末尾 12 条、
	// 最多 8 句，而 claim 可能概括的是更早的一轮 —— 只比候选句会大面积退回"模型随手标的那个"。
	if turns, err := db.SessionTurns(sid, 200); err == nil {
		refs := make([]store.EventRef, 0, len(turns))
		for _, t := range turns {
			refs = append(refs, store.EventRef{ID: t.ID, Text: t.Text})
		}
		if ids := topMatching(claim, refs, 3, 0.25); ids != "" {
			return ids
		}
	}
	return fmt.Sprint(modelEvent)
}

// sentenceRefs 候选句 → (id, text) 列表。
func sentenceRefs(cands []digest.Sentence) []store.EventRef {
	out := make([]store.EventRef, 0, len(cands))
	for _, c := range cands {
		out = append(out, store.EventRef{ID: c.EventID, Text: c.Text})
	}
	return out
}

// topMatching 在候选里按 bigram 覆盖率取前 max 条（覆盖率 ≥ minCov），返回逗号分隔的 id。
// 一条都不达标就返回空串（调用方决定退回什么）。
func topMatching(claim string, refs []store.EventRef, max int, minCov float64) string {
	want := bigramSet(claim)
	if len(want) == 0 {
		return ""
	}
	type hit struct {
		id  int64
		cov float64
	}
	var scored []hit
	for _, r := range refs {
		have := bigramSet(r.Text)
		if len(have) == 0 {
			continue
		}
		inter := 0
		for b := range want {
			if _, ok := have[b]; ok {
				inter++
			}
		}
		if cov := float64(inter) / float64(len(want)); cov >= minCov {
			scored = append(scored, hit{r.ID, cov})
		}
	}
	if len(scored) == 0 {
		return ""
	}
	sort.Slice(scored, func(a, b int) bool { return scored[a].cov > scored[b].cov })
	if len(scored) > max {
		scored = scored[:max]
	}
	ids := make([]string, 0, len(scored))
	for _, s := range scored {
		ids = append(ids, fmt.Sprint(s.id))
	}
	return strings.Join(ids, ",")
}

// bigramSet 中文 2-gram 集合（与召回侧同一套 store.Bigrams，但这里只做粗匹配）。
func bigramSet(s string) map[string]struct{} {
	out := map[string]struct{}{}
	// store.Bigrams 返回的是**空格分隔的一个字符串**（FTS 的 MATCH 串格式），不是切片
	for _, b := range strings.Fields(store.Bigrams(store.Normalize(s))) {
		out[b] = struct{}{}
	}
	return out
}

// cardProject 卡的 project（空串时归到 ”，与 store 的默认一致）。
func cardProject(c store.Card) string { return strings.TrimSpace(c.Project) }

// parseFactOut 解析模型输出：允许外面套 ```json 围栏，也允许多余空白。
func parseFactOut(s string) ([]factRow, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	var wrap struct {
		Facts []factRow `json:"facts"`
		Ops   []factRow `json:"ops"`
	}
	if err := json.Unmarshal([]byte(s), &wrap); err == nil {
		if len(wrap.Ops) > 0 {
			return wrap.Ops, true
		}
		// 空 ops 数组 = 模型说"这次没有值得记的"，是合法结局，不能当解析失败
		if len(wrap.Facts) == 0 && strings.Contains(s, "\"ops\"") {
			return nil, true
		}
		return wrap.Facts, true
	}
	// 有的模型会直接吐数组
	var arr []factRow
	if err := json.Unmarshal([]byte(s), &arr); err == nil {
		return arr, true
	}
	return nil, false
}

// sessionValidAt 会话的事实成立时间：会话开始时间优先（一条事实属于整个会话，
// 而 claim 可能概括的是更早的一轮），拿不到就回落到 0（由 store 兜到 built_at）。
func sessionValidAt(db *store.DB, sid string) int64 {
	if ts, err := db.SessionStartedAt(sid); err == nil && ts > 0 {
		return ts
	}
	return 0
}

// validChange 一条回写的校验，返回归一化后的 op。ok=false 表示整条丢。
//
// 与老版 validFact 的差别：按结局分别校验 —— add 要 subject+claim，update 要 claim+target_id，
// delete 要 target_id（claim 可空）。**四种结局都要求 event 属于本会话**：
// 没出处的 update/delete 是"凭印象改库"，比没出处的新增危险得多（它会抹掉已有的东西）。
// receiptTokens 过程回执的标记词：出现了就不是"当前状态"，是"这次干到哪了"。
//
// 为什么这类必须拦（2026-12-07 实测）：免费通道跑 20 个会话，模型抽出来的
// subject 大半是「CLI 审查范围」「本轮改动」，claim 是"已提交/全绿/范围内"——
// 格式全对、回写全过，但那条事实三天后就是假的，而事实层的判据是
// "该召回的 recall 得到"（en-facts-v2 事实命中），过程回执只占召回名额不产证据。
// 名单取窄：只放**明确的过程词**，宁可漏拦几条，也别把"已迁移到 X"这种真状态拦掉。
var receiptTokens = []string{
	"已提交", "已发布", "已合入", "已推送", "已修好", "已完成", "已实现", "已改完",
	"本次", "本轮", "这次", "当前版本", "全绿", "测试通过", "构建通过", "全部通过",
	"审查范围", "改动范围", "范围内", "待办", "下一步", "剩余工作",
}

// isProcessReceipt subject/claim 里出现过程回执标记词。
func isProcessReceipt(subject, claim string) bool {
	hay := subject + "\u0000" + claim
	for _, t := range receiptTokens {
		if strings.Contains(hay, t) {
			return true
		}
	}
	return false
}

func validChange(fr factRow, allowed map[int64]struct{}) (string, bool) {
	sub := strings.TrimSpace(fr.Subject)
	claim := strings.TrimSpace(fr.Claim)
	if len([]rune(sub)) > factSubjectMaxRunes || len([]rune(claim)) > factClaimMaxRunes {
		return "", false
	}
	op := strings.ToLower(strings.TrimSpace(fr.Op))
	if op == "" {
		op = store.FactOpAdd
	}
	switch op {
	case store.FactOpNoop:
		return op, true // 什么都不写，不必带出处
	case store.FactOpAdd:
		if sub == "" || claim == "" {
			return "", false
		}
	case store.FactOpUpdate:
		if claim == "" || fr.TargetID == 0 {
			return "", false
		}
	case store.FactOpDelete:
		if fr.TargetID == 0 {
			return "", false
		}
	default:
		return "", false // op 拼错：不要静默当 add
	}
	if fr.Event == 0 {
		return "", false
	}
	if _, ok := allowed[fr.Event]; !ok {
		return "", false // 出处不属于这个会话：整条丢（跨会话引用是最难查的假记忆）
	}
	return op, true
}

func factLsCmd() *cobra.Command {
	var dbPath, project, state, at string
	var limit int
	c := &cobra.Command{
		Use:   "ls",
		Short: "列事实（默认只看 active；--at 看「当时是什么状态」）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var facts []store.Fact
			if at != "" {
				ms, perr := parseWhen(at)
				if perr != nil {
					return perr
				}
				facts, err = db.ListFactsAt(project, ms, limit)
			} else {
				facts, err = db.ListFacts(project, state, limit)
			}
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(facts) == 0 {
				fmt.Fprintln(out, "还没有事实（mnemo model on fact-extract && mnemo fact build --export …）")
				return nil
			}
			for _, f := range facts {
				mark := " "
				if f.State != "active" {
					mark = "×"
				}
				span := ""
				if f.ValidAt > 0 {
					span = "（自 " + time.UnixMilli(f.ValidAt).Format("2006-01-02") + " 起"
					if f.InvalidAt > 0 {
						span += "，至 " + time.UnixMilli(f.InvalidAt).Format("2006-01-02")
					}
					span += "）"
				}
				fmt.Fprintf(out, "%s %-6d %-14s %s%s\n", mark, f.ID, oneLine(f.SubjectRaw, 14), oneLine(f.Claim, 90), span)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&project, "project", "", "只看这个项目")
	f.StringVar(&state, "state", "", "active（默认）| superseded | invalid | all")
	f.StringVar(&at, "at", "", "看某个时刻为真的事实：2026-03-01 / 2026-03 / 7d（与 timeline --since 同一套写法）")
	f.IntVar(&limit, "limit", 200, "最多几条")
	return c
}

// parseWhen 把 "2026-03-01" / "2026-03" / "7d" / "3h" 解析成毫秒时间戳。
//
// 只支持这几种写法：事实层的时间窗查询是为了回答"当时"，不是通用时间表达式解析器。
func parseWhen(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("需要时间：2026-03-01 / 2026-03 / 7d（空值不能解析）")
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	if t, err := time.ParseInLocation("2006-01", s, time.Local); err == nil {
		return t.AddDate(0, 1, 0).Add(-time.Millisecond).UnixMilli(), nil // 整个月：取月末
	}
	// Go 的 ParseDuration 不认 "d"/"w"（时间线与 bench 的 --since 都允许），这里补上
	for unit, hours := range map[string]int{"d": 24, "w": 24 * 7} {
		if strings.HasSuffix(s, unit) {
			if n, err := strconv.Atoi(strings.TrimSuffix(s, unit)); err == nil && n > 0 {
				return time.Now().Add(-time.Duration(n*hours) * time.Hour).UnixMilli(), nil
			}
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d).UnixMilli(), nil
	}
	return 0, fmt.Errorf("看不懂的时间 %q（支持 2026-03-01 / 2026-03 / 7d / 3h）", s)
}

// factShowCmd 看一条事实的**出处原文**。
//
// 为什么这个命令是必需的（而不是 nice-to-have）：事实层的全部说服力在"每条带出处"，
// 但如果用户只能看到 `fact ls` 那一行 claim，就没法核对 —— 实测 62 条里有 11 条的
// claim 与对应会话原文的 bigram 覆盖率 < 0.5（多数是"从笔记/文件概括来的"，
// 少数是措辞与原文差得远）。能不能点回原文，决定了这是"记忆"还是"模型的印象"。
func factShowCmd() *cobra.Command {
	var dbPath string
	var limit int
	c := &cobra.Command{
		Use:   "show <id>",
		Short: "看一条事实的出处与原文片段（核验它是不是真的）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var id int64
			if _, err := fmt.Sscan(args[0], &id); err != nil {
				return fmt.Errorf("id 要是数字：%s", args[0])
			}
			f, err := db.FactByID(id)
			if err != nil {
				return fmt.Errorf("没有 id=%d 的事实", id)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "#%d %s\n", f.ID, f.SubjectRaw)
			fmt.Fprintf(out, "  %s\n", f.Claim)
			fmt.Fprintf(out, "  状态 %s · 项目 %s · %s · 来源 %s\n",
				f.State, projectName(f.Project), agoText(f.BuiltAt), oneLineText(f.Model, 24))
			if f.SupersededBy > 0 {
				fmt.Fprintf(out, "  已被 #%d 取代（fact show %d 看新的）\n", f.SupersededBy, f.SupersededBy)
			}
			if f.SessionID != "" {
				fmt.Fprintf(out, "  来源会话 %s\n", shortID(f.SessionID))
			}
			ids := parseEventIDs(f.EventIDs)
			if len(ids) == 0 {
				fmt.Fprintln(out, "  （这条没有记出处：可能是旧数据或手工写入）")
				return nil
			}
			fmt.Fprintf(out, "\n出处（%d 条事件）：\n", len(ids))
			for _, eid := range ids {
				text, err := db.EventText(eid)
				if err != nil {
					fmt.Fprintf(out, "  [%d] （事件已不存在）\n", eid)
					continue
				}
				// 显示 claim 在原文里的**那一段**，而不是事件开头 400 字：
				// 实测 #57 的出处事件是一份多段长汇报，rerank 那句在它的中段 ——
				// 只打开头会让人以为"出处对不上"（我第一版就是这么误判的）。
				fmt.Fprintf(out, "  [%d] %s\n", eid, indentText(oneLine(snippetAround(text, f.Claim, limit), limit), "      "))
			}
			fmt.Fprintln(out, "\n（原文可能包含状态回执；事实是模型从素材里抽的概括，请对照原文核验。）")
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.IntVar(&limit, "limit", 400, "每条出处显示多少字符")
	return c
}

// snippetAround 截出 claim 在原文里的那一段（前后各留一点上下文）。
//
// 做法：从 claim 的最长匹配子串开始找（claim 短，O(L²) 无所谓），
// 命中就从命中点前 60 个字符起截 limit 长度，两端加省略号。
// 完全找不到匹配就退回开头（至少让人看到"原文长什么样"）。
func snippetAround(text, claim string, limit int) string {
	if limit <= 0 {
		limit = 400
	}
	r := []rune(text)
	c := []rune(strings.TrimSpace(claim))
	if len(r) <= limit || len(c) == 0 {
		return text
	}
	pos := -1
	// 从长到短试 claim 的子串：长度 ≥6 才值得找（再短全是巧合）
	for l := len(c); l >= 6 && pos < 0; l-- {
		for s := 0; s+l <= len(c); s++ {
			if i := strings.Index(text, string(c[s:s+l])); i >= 0 {
				// 字节位置 → rune 位置
				pos = len([]rune(text[:i]))
				break
			}
		}
	}
	if pos < 0 {
		pos = 0
	}
	start := pos - 60
	if start < 0 {
		start = 0
	}
	end := start + limit
	if end > len(r) {
		end = len(r)
		start = end - limit
		if start < 0 {
			start = 0
		}
	}
	out := strings.TrimSpace(string(r[start:end]))
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

// parseEventIDs 解析 event_ids（逗号分隔的十进制 id）。
func parseEventIDs(s string) []int64 {
	var out []int64
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var id int64
		if _, err := fmt.Sscan(part, &id); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// indentText 多行文本的后续行加缩进（README 风格的小工具）。
func indentText(s, pad string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n"+pad)
}

// factReindexCmd 重算出处的多条列表（不重新抽事实，不调模型）。
//
// 场景：早期导入的 facts 只存了模型标的那**一个** event id，`fact show` 点回去常对不上。
// 这个命令用卡片候选句重算一遍出处（纯本地、零模型）。
func factReindexCmd() *cobra.Command {
	var dbPath string
	var dry bool
	c := &cobra.Command{
		Use:   "reindex",
		Short: "重算事实的出处列表（零模型；修早期只存单个 event id 的数据）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			facts, err := db.ListFacts("", "all", 100000)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fixed, same := 0, 0
			perSession := map[string][]digest.Sentence{}
			for _, f := range facts {
				if f.SessionID == "" {
					continue
				}
				cands, ok := perSession[f.SessionID]
				if !ok {
					cands, _ = digest.CardCandidates(db, f.SessionID)
					perSession[f.SessionID] = cands
				}
				old := parseEventIDs(f.EventIDs)
				if len(old) == 0 {
					continue
				}
				got := supportingEventIDs(db, f.SessionID, f.Claim, old[0], cands)
				if got == f.EventIDs {
					same++
					continue
				}
				if !dry {
					if err := db.SetFactEventIDs(f.ID, got); err != nil {
						return err
					}
				}
				fixed++
			}
			fmt.Fprintf(out, "重算出处：改动 %d 条 · 不变 %d 条%s\n", fixed, same, map[bool]string{true: "（--dry：未写入）"}[dry])
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.BoolVar(&dry, "dry", false, "只看会改多少条")
	return c
}

func factRmCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "rm <id>",
		Short: "删一条事实（人纠正模型抽错的）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var id int64
			if _, err := fmt.Sscan(args[0], &id); err != nil {
				return fmt.Errorf("id 要是数字：%s", args[0])
			}
			ok, err := db.DeleteFact(id)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("没有 id=%d 的事实", id)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已删 fact %d\n", id)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

func factStatsCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "stats",
		Short: "事实层覆盖（总数 / active / 有事实的会话数 / 已关闭主题数）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.OpenRead(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			total, active, sessions, err := db.FactStats()
			if err != nil {
				return err
			}
			closed, err := db.ClosedSubjects()
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "事实 %d 条（active %d）· 覆盖 %d 个会话 · 已关闭主题 %d 个\n",
				total, active, sessions, closed)
			if closed > 0 {
				// 让"主题被判死"这件事看得见：`fact ls --state invalid` 能看到都是哪些
				fmt.Fprintf(cmd.OutOrStdout(), "已关闭 = 模型判过「不再成立」（delete 结局），复查：mnemo fact ls --state invalid\n")
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}
