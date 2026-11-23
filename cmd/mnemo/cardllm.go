package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 卡片首屏改写（`card build --writer llm`）：两段式，**mnemo 自己不发模型请求**。
//
// 为什么改 `lead` 而不是 `digest`：
//   - `lead` 就是为这件事加的列（schema v8）：只服务注入的 120 rune 窗口，
//     **不进 FTS、不参与召回**，reflect 摘要与模型写页读的是 `digest` —— 两栏互不影响
//     （docs/bench-tuning.md §82.2）。所以改写它连回归面都没有；
//   - 回滚只需一行：`lead` 空 = 回退到 digest，即改动前的行为。
//
// 为什么值得试（§82 的四种**规则**策略都不如"末行首行"）：
// 那四种策略都是在**同一段文字里换句子**，而这次让模型在候选句上**重写压缩**。
//
// ⚠️ **试完了，负结果（docs/bench-tuning.md §88）**：
//
//	en-facts-v2 事实 11/59 → **2/59**（v1 提示词）/ **3/59**（v2 要求保留锚点）
//	en-holdout 事实 31/59 → **9/59**
//
// 归因不是提示词没写清：P0（末行首行）能命中事实，是因为它**本来就是原文**，
// 命令/路径/端口原样带着；让它压成一句 120 字符的概括，必然先把这些长名词换成上位词。
// 与 §76、§82 同一条规律：**首屏的价值来自"它是原文的一段"，不来自"它更像结论"**。
//
// 所以本能力**默认关且不建议开**（只保留作为底座：两段式管线 + 引用校验可以给
// 以后的"追加式"改写复用）。下面的守卫依然有效，别因为负结果就把它们拆了。
//
// 三条硬约束（写进提示词，也在回写侧校验）：
//  1. 只用素材里的事实；
//  2. 一句话，≤120 个字符（注入窗口就这么宽，写长了等于没写）；
//  3. 句末必须标来源事件 `[事件id]` —— 回写侧逐句校验它属于本会话，
//     一条都没有就**整卡丢弃**，退回 digest。记忆系统最不能犯的错是"记错但很确定"。
const cardLLMPrompt = `你在给一个本地记忆库写「一句话首屏」。这句话会出现在注入给 agent 的 800 字节记忆块里，
只占 120 个字符，是 agent 看到这个会话时读到的第一句。

硬约束：
1. 只能用素材里出现的事实，不许补充、推测、引入新事实；
2. 只输出一句话，不超过 120 个字符，不要换行、不要标题、不要引号、不要"本会话/本卡/本文"这类自指；
3. 句末用方括号标来源事件 id（素材里每条候选句都带出处，例如 ……[123456]）；
4. 写"这次定了什么 / 为什么这么定 / 踩了什么坑"，**不要**写"已提交/已推送/工作区 0 项变更"这类过程回执；
5. **尽量保留具体锚点**：命令、路径、文件名、端口、版本号、标识符原样留在这句话里；
   宁可省掉主语与"确认/完成/已解决"这类空话，也要留下那个名词（这条比句子通顺重要）；
6. 素材是中文就用中文写，是英文就用英文写。

素材：
%s`

// cardLLMLimit 首屏的字符上限（与 cardLine 的 oneLine(s, 120) 同一个窗口）。
const cardLLMLimit = 120

// cardLLMMinBody 去掉引用后至少要有这么多字符（防"只交一个 [123456]"）。
const cardLLMMinBody = 10

// cardLLMMaterialLimit 一张卡素材的字节上限（成本主要由输入决定）。
const cardLLMMaterialLimit = 1500

// cardEventRef 首屏里的事件引用 `[123456]`。
var cardEventRef = regexp.MustCompile(`\[(\d{1,12})\]`)

// cardMaterial 一张卡的素材（≤1.5 KB）：标题、抽取式摘要、带出处的候选结论句、关键词。
func cardMaterial(db *store.DB, c store.Card) string {
	var b strings.Builder
	fmt.Fprintf(&b, "标题：%s\n", oneLine(c.Title, 120))
	if p := projectName(c.Project); p != "" {
		fmt.Fprintf(&b, "项目：%s\n", p)
	}
	if d := conclusionPart(c.Digest); d != "" {
		fmt.Fprintf(&b, "现有摘要（抽取式，供参考，不要照抄）：%s\n", oneLine(d, 300))
	}
	cands, _ := digest.CardCandidates(db, c.SessionID)
	if len(cands) > 0 {
		b.WriteString("\n候选结论句（方括号里是出处，引用它）：\n")
		for _, s := range cands {
			fmt.Fprintf(&b, "- [%d] %s\n", s.EventID, oneLine(s.Text, 240))
		}
	}
	if k := strings.TrimSpace(c.Keywords); k != "" {
		fmt.Fprintf(&b, "\n关键词：%s\n", oneLine(k, 200))
	}
	return store.TruncateUTF8(b.String(), cardLLMMaterialLimit)
}

// conclusionPart 卡摘要里的"结论"那段（`digest` 是 `结论: … / 文件: … / 命令: …`）。
func conclusionPart(digest string) string {
	d := strings.TrimSpace(digest)
	if i := strings.Index(d, " / "); i > 0 {
		d = d[:i]
	}
	d = strings.TrimPrefix(d, "结论:")
	d = strings.TrimPrefix(d, "Conclusion:")
	return strings.TrimSpace(d)
}

// exportCardLLM 把每张卡的首屏素材写成 JSONL（一行一卡：id + payload）。
func exportCardLLM(db *store.DB, cards []store.Card, path string, out io.Writer) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	for _, c := range cards {
		if err := enc.Encode(map[string]any{
			"id":      c.ID,
			"payload": fmt.Sprintf(cardLLMPrompt, cardMaterial(db, c)),
		}); err != nil {
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "已导出 %d 张卡的首屏素材 → %s\n", len(cards), path)
	fmt.Fprintln(out, "下一步：让 llm_cmd 那份批处理吃它（每行 {\"id\",\"payload\"}，回 {\"id\",\"out\"}），再")
	fmt.Fprintf(out, "        mnemo card build --writer llm --import <结果文件> --from %s\n", path)
	return nil
}

// importCardLLM 回写模型写的首屏。返回 applied（采用）/ fallback（退回 digest）条数。
//
// 四条校验，每条都有理由：
//   - 卡必须存在；
//   - 单行、非空、去掉引用后 ≥10 字符（模型没守模板）；
//   - ≤120 字符（注入窗口；超了会被 oneLine 截断，等于模型白写）；
//   - **至少引用一条本会话的事件 id**（模型的缺陷是"编一句话"，这条是唯一廉价的落地检查）。
func importCardLLM(db *store.DB, path, fromPath string, out io.Writer) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	// --from（导出文件）让 import 能吃批处理的原样输出：{"i":序号} 没有卡 id，
	// 按导出文件的行序映射回去 —— 否则两段式会退化成"用户先写一段 jq"。
	exportIDs, err := readExportIDs(fromPath)
	if err != nil {
		return 0, 0, err
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	applied, fallback := 0, 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID  int64  `json:"id"`
			I   *int   `json:"i"`
			Out string `json:"out"`
			OK  *bool  `json:"ok"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			fallback++
			continue
		}
		if row.OK != nil && !*row.OK {
			fallback++ // 批处理自己标记失败
			continue
		}
		id := row.ID
		if id == 0 && row.I != nil && *row.I >= 0 && *row.I < len(exportIDs) {
			id = exportIDs[*row.I]
		}
		if id == 0 {
			fallback++
			continue
		}
		var sid string
		if err := db.R().QueryRow(`SELECT session_id FROM cards WHERE id = ?1`, id).Scan(&sid); err != nil {
			fallback++ // 卡被删了
			continue
		}
		body := strings.TrimSpace(row.Out)
		if !validCardLead(body) {
			fallback++
			continue
		}
		ids, err := db.EventIDsOf(sid)
		if err != nil {
			return applied, fallback, err
		}
		if !citesCardEvent(body, ids) {
			fallback++ // 没标出处 / 标的是别的会话：退回 digest
			continue
		}
		if err := db.SetCardLead(sid, body); err != nil {
			return applied, fallback, err
		}
		applied++
	}
	if err := sc.Err(); err != nil {
		return applied, fallback, err
	}
	fmt.Fprintf(out, "模型写首屏：%d 张采用 / %d 张退回 digest（没守模板或没标出处）\n", applied, fallback)
	return applied, fallback, nil
}

// validCardLead 一句话、非空、≤120 字符（引用之外还有正文）。
func validCardLead(body string) bool {
	if body == "" || strings.ContainsAny(body, "\r\n") {
		return false
	}
	if len([]rune(body)) > cardLLMLimit {
		return false
	}
	rest := cardEventRef.ReplaceAllString(body, "")
	return len([]rune(strings.TrimSpace(rest))) >= cardLLMMinBody
}

// citesCardEvent 首屏里有没有引用**本会话**的事件 id（至少一条）。
//
// 为什么不是"引用任一事件"：跨会话引用意味着模型把别的会话的结论搬过来了，
// 那是假记忆里最难查的一种（点回原文也"确实存在"）。
func citesCardEvent(body string, ids []int64) bool {
	if len(ids) == 0 {
		return false
	}
	set := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	for _, m := range cardEventRef.FindAllStringSubmatch(body, -1) {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			continue
		}
		if _, ok := set[n]; ok {
			return true
		}
	}
	return false
}
