package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 模型写页（§73 方案 B）：两段式，**mnemo 自己不发模型请求**。
//
// 为什么是两段式而不是内置 HTTP 调用：与 `note refine` / `doc2query` 同一条路径 ——
// 模型走 `llm_cmd` 外部批处理（免费档 GLM-4-9B 实测 0 元 / 0.5 s 一条），
// 时序、计费、换模型全在 mnemo 之外；库坏了也绝不会是"某次模型调用"弄坏的。
//
// 为什么值得做：抽取式页把"什么/哪里/谁"摆整齐（盲评 1.80），但答不了"为什么"；
// 页的价值恰恰在那句话。实测 20 簇全量模型写 = 73.5k 字符输入、0.0939 元、单页 p50 32 s。
//
// 三条硬约束（写进提示词，也在回写侧校验）：
//  1. 只用素材里的事实；
//  2. 每句末尾标来源会话 id（`[01a0000f]`）—— 回写侧**没有任一成员会话引用就丢弃**，
//     退回抽取式正文。这条比"看起来通顺"重要：记忆系统最不能犯的错是"记错但很确定"。
//  3. 页的 source 仍是 `cluster` —— 聚类页在召回里被硬性跳过（pages.go），所以
//     换正文对排名**零影响**（零回归风险，这也是可以放开写的原因）。
const pageLLMPrompt = `你在给一个本地记忆库写一页「结论」。素材是该簇的会话卡片、笔记与涉及文件。

硬约束：
1. 只能使用素材里出现的事实，不许补充、推测、引入新事实；
2. 每句话末尾用方括号标来源会话 id（素材每条以 [xxxxxxxx] 开头），例如：……。[01a0000f]
3. 只输出下面两段，不要别的段落：
   ## 结论
   - 要点一（一行一条，2~4 条）
4. 素材是中文就用中文写，是英文就用英文写；不要"本文/本页"这类自指，不要客套话。

素材：
%s`

// pageLLMLimit 一页正文的字节上限（与 PageMaxBytes 同一量级，留出页脚空间）。
const pageLLMLimit = 1500

// pageEntry 一页 + 它的簇（导出素材与回写定位都用它）。
//
//	tQuestion 是**最终写进库的那个问题**（抽取式会给簇换一个更像人话的身份），
//	不是 ClusterPage.Question —— 用后者回查会一个也找不到。
type pageEntry struct {
	ID       int64
	Question string
	Cluster  retrieve.ClusterPage
}

// pageMaterial 一簇的素材（≤1.5 KB）：标题、成员会话的卡片摘要、笔记、涉及文件。
//
// 给模型的东西必须**已经是最浓缩的结论句**（cards.digest），不是原文 ——
// 否则 570 个会话的原文塞不进一次调用，成本也会失控。
func pageMaterial(db *store.DB, c retrieve.ClusterPage) string {
	var b strings.Builder
	fmt.Fprintf(&b, "簇标题：%s\n项目：%s\n", c.Title, projectName(c.Project))
	sids := c.Sessions
	if len(sids) > 8 {
		sids = sids[:8]
	}
	cards, _ := db.CardsBySessionIDs(sids)
	b.WriteString("\n会话卡片：\n")
	for _, sid := range sids {
		title, _ := sessionBrief(db, sid)
		digest := ""
		if card, ok := cards[sid]; ok {
			digest = strings.TrimSpace(card.Digest)
		}
		if digest == "" {
			digest = strings.TrimSpace(title)
		}
		fmt.Fprintf(&b, "[%s] %s：%s\n", shortID(sid), oneLine(title, 60), oneLine(digest, 300))
	}
	if notes := notesOfSessions(db, c.Sessions, 6); len(notes) > 0 {
		b.WriteString("\n笔记（人写/导入的事实）：\n")
		for _, n := range notes {
			fmt.Fprintf(&b, "- %s\n", oneLine(n, 200))
		}
	}
	if paths := topPaths(db, c.Sessions, 6); len(paths) > 0 {
		b.WriteString("\n涉及的文件：\n")
		for _, p := range paths {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	// 素材本身也要有上限：模型写页的成本主要由输入决定
	return store.TruncateUTF8(b.String(), 3000)
}

// exportPageLLM 把每页的素材写成 JSONL（一行一页：id + payload）。
func exportPageLLM(db *store.DB, entries []pageEntry, path string, out io.Writer) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	for _, e := range entries {
		if err := enc.Encode(map[string]any{
			"id":      e.ID,
			"payload": fmt.Sprintf(pageLLMPrompt, pageMaterial(db, e.Cluster)),
		}); err != nil {
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "已导出 %d 页素材 → %s\n", len(entries), path)
	fmt.Fprintln(out, "下一步：让 llm_cmd 那份批处理吃它（sniff: 每行 {\"id\",\"payload\"}，回 {\"id\",\"out\"}），再")
	fmt.Fprintf(out, "        mnemo page build --writer llm --import <结果文件>\n")
	return nil
}

// importPageLLM 回写模型写的正文。返回 applied（采用）/ fallback（退回抽取式）条数。
//
// 校验只有三条，但每条都有理由：
//   - 页必须存在且 source=cluster（人工页/pinned 页绝不被模型覆盖）；
//   - 正文非空、≤1500 B（超长的是模型没守模板）；
//   - **必须引用至少一个成员会话 id**（零模型的缺陷是"摆不出一句话"，
//     模型的缺陷是"编一句话"，这条引用校验是唯一廉价的落地检查）。
func importPageLLM(db *store.DB, path, fromPath string, out io.Writer) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	// --from（导出文件）让 import 能吃饭处理入口的原样输出：它的行是 {"i":序号,"out":…}，
	// 没有页 id。不接这一步，用户得自己写 jq 拼 id —— 两段式就会变成“先写脚本”。
	exportIDs, err := readExportIDs(fromPath)
	if err != nil {
		return 0, 0, err
	}

	pages, err := db.ListPages("", 100000)
	if err != nil {
		return 0, 0, err
	}
	byID := map[int64]store.Page{}
	for _, p := range pages {
		byID[p.ID] = p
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
			fallback++ // 批处理自己标记失败：退回抽取式
			continue
		}
		id := row.ID
		if id == 0 && row.I != nil && *row.I >= 0 && *row.I < len(exportIDs) {
			id = exportIDs[*row.I]
		}
		p, ok := byID[id]
		if !ok || p.Source != "cluster" || p.Pinned {
			fallback++ // 人工页 / 已删页：不碰
			continue
		}
		body := strings.TrimSpace(row.Out)
		if len(body) == 0 || len(body) > pageLLMLimit || !citesMember(body, p.Sessions) {
			fallback++ // 没守提示词（尤其没标来源）：退回抽取式正文
			continue
		}
		full := body + "\n\n> 本页由 `mnemo page build --writer llm`（离线批处理）生成，未经人工确认；每条后面是它的来源会话。\n"
		if ok, err := db.UpdatePage(p.ID, store.PagePatch{ContentMD: full, Author: "model:llm"}); err != nil {
			return applied, fallback, err
		} else if ok {
			applied++
		}
	}
	if err := sc.Err(); err != nil {
		return applied, fallback, err
	}
	fmt.Fprintf(out, "模型写页：%d 页采用 / %d 页退回抽取式（缺引用或超长）\n", applied, fallback)
	return applied, fallback, nil
}

// citesMember 正文里有没有引用任何一个成员会话（`[01a0000f]` 形式）。
func citesMember(body string, sessions []string) bool {
	for _, sid := range sessions {
		if strings.Contains(body, "["+shortID(sid)+"]") || strings.Contains(body, sid) {
			return true
		}
	}
	return false
}

// readExportIDs 读导出文件（--export 的产物）里的页 id 顺序（空路径 = 不支持 {"i"} 映射）。
func readExportIDs(path string) ([]int64, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var ids []int64
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID int64 `json:"id"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			return nil, fmt.Errorf("导出文件坏行：%s", tailText(line, 80))
		}
		ids = append(ids, row.ID)
	}
	return ids, sc.Err()
}

// clusterPageIndex 页 id 索引：question → id（build 之后把簇和刚写进去的页对上）。
func clusterPageIndex(db *store.DB) map[string]int64 {
	out := map[string]int64{}
	pages, err := db.ListPages("", 100000)
	if err != nil {
		return out
	}
	for _, p := range pages {
		if p.Source == "cluster" && !p.Pinned {
			out[p.Project+"\x00"+p.Question] = p.ID
		}
	}
	return out
}
