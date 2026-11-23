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

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// 周报归纳（结论层分层 + 周期调度，落到两段式离线批）。
//
// 它喂的是**已经落库的结论**（笔记 / 事实 / 页），不是原始 transcript：
//   - 原始对话动辄几十万 token，喂进去既贵又会把"结论"淹在过程里；
//   - 库里已经有零模型抽好的三层结论，周报要做的是"把这周的结论编排成一段话"；
//   - 每条输出必须带引用（note:/fact:/page: id），否则它只是一段没人能核对的话。
//
// 输出落成 kind=fact 的笔记，默认 state=pending（模型写的归纳要先被人看一眼再进召回）。
const digestPrompt = `你在维护一个本地记忆库的「周报」。素材是这一段时间落库的**结论**（笔记 / 事实 / 页），不是原始对话。

任务：把素材归纳成 1~5 条要点，覆盖这段时间真正定下来的事。

输出（**只输出一行 JSON**，不要别的文字）：
{"digest":[{"text":"一句话归纳","refs":["note:12","fact:34"]}]}

规则：
1. 只用素材里的内容，不许补充、推测；
2. 每条**必须带 ≥1 个 ref**，ref 从素材里原样复制（note:<id> / fact:<id> / page:<id>）；
3. text ≤80 字，写"定成了什么 / 改成了什么 / 踩了什么坑"，不写"本周完成了"这类过程话术；
4. 同一件事只写一条；两条互相矛盾的结论要在 text 里点出"改成了"，不要并列；
5. 素材里没有值得归纳的就返回空数组。

素材（自 %s 起）：
%s`

const (
	digestMaterialBytes = 6000
	digestTextMaxRunes  = 100
	digestMaxNotes      = 5
	digestDefaultLimit  = 5
	// digestLastKey meta 里的"上次归纳时间"（`mnemo llm status` 的待处理口径靠它）
	digestLastKey = "digest_last_at"
)

func digestCmd() *cobra.Command {
	var dbPath, since, project, exportPath, importPath, state string
	var limit int
	var dry bool
	c := &cobra.Command{
		Use:   "digest",
		Short: "周报归纳：把这周的结论（笔记/事实/页）编成带引用的一条条要点",
		Long: `两段式（mnemo 自己不发模型请求）：
  mnemo digest --since 7d --export /tmp/digest.jsonl
  → 批处理（每行 {"id","payload"} → 回 {"id","out"}，out 是 {"digest":[…]}）→
  mnemo digest --import /tmp/digest.out.jsonl --from /tmp/digest.jsonl

素材是**已落库的结论**（笔记/事实/页），不是原始对话；每条输出必须带 ref（note:/fact:/page: id），
ref 必须存在且在这一窗口里，否则整条丢弃。落库是 kind=fact 的笔记，默认 state=pending
（模型写的归纳要先被人看一眼再进召回；--state accepted 可跳过这一步）。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if err := requireTierFor(db, "digest"); err != nil {
				return err
			}
			sinceMS, err := parseWhen(since)
			if err != nil {
				return err
			}
			bundle := digestMaterial(db, sinceMS, project)
			if importPath != "" {
				_, _, err := importDigest(db, importPath, fromPathOf(cmd), bundle, project, state, out)
				return err
			}
			if dry {
				fmt.Fprintf(out, "窗口：自 %s（%d 条笔记 / %d 条事实 / %d 页）\n",
					time.UnixMilli(sinceMS).Format("2006-01-02 15:04"), len(bundle.Notes), len(bundle.Facts), len(bundle.Pages))
				return nil
			}
			if exportPath == "" {
				return fmt.Errorf("两段式：先 `--export /tmp/digest.jsonl`，批处理跑完再 `--import <结果> --from /tmp/digest.jsonl`")
			}
			if bundle.empty() {
				fmt.Fprintln(out, "这一窗口没有新结论（笔记/事实/页都没更新）—— 不用归纳")
				return nil
			}
			if !modelcfg.Enabled(db, "digest") {
				return fmt.Errorf("digest 开关没开：mnemo model on digest")
			}
			f, err := os.Create(exportPath)
			if err != nil {
				return err
			}
			defer f.Close()
			bw := bufio.NewWriter(f)
			if err := json.NewEncoder(bw).Encode(map[string]any{
				"id":      "digest",
				"payload": fmt.Sprintf(digestPrompt, time.UnixMilli(sinceMS).Format("2006-01-02"), bundle.text()),
			}); err != nil {
				return err
			}
			if err := bw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out, "已导出周报素材（%d 条笔记 / %d 条事实 / %d 页）→ %s\n",
				len(bundle.Notes), len(bundle.Facts), len(bundle.Pages), exportPath)
			fmt.Fprintf(out, "下一步：批处理后 mnemo digest --import <结果> --from %s\n", exportPath)
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&since, "since", "7d", "窗口起点：7d / 24h / 2026-11-01（与 timeline --since 同一套写法）")
	f.StringVar(&project, "project", "", "只看这个项目")
	f.StringVar(&exportPath, "export", "", "导出素材到 JSONL")
	f.StringVar(&importPath, "import", "", "回写模型归纳的结果")
	f.String("from", "", "（--import）导出文件；批处理输出是 {\"i\":序号} 时按它映射")
	f.StringVar(&state, "state", "pending", "落库笔记的状态：pending（默认，等人确认）/ accepted")
	f.IntVar(&limit, "limit", digestDefaultLimit, "最多落几条归纳")
	f.BoolVar(&dry, "dry", false, "只看窗口里有多少素材")
	return c
}

// digestBundle 一个窗口的归纳素材（三层结论）。
type digestBundle struct {
	since int64
	Notes []store.Note
	Facts []store.Fact
	Pages []store.Page
}

func (b digestBundle) empty() bool { return len(b.Notes)+len(b.Facts)+len(b.Pages) == 0 }

// text 渲染成提示词里的素材段（每条都带 ref id）。
//
// 顺序固定：笔记（人写/确认过的）→ 事实（模型抽的、会被取代）→ 页（一段过程的聚合）。
// 预算按字节截断：素材喂太多会把 idf 摊薄，也会让模型开始"总结素材"而不是归纳结论。
func (b digestBundle) text() string {
	var sb strings.Builder
	if len(b.Notes) > 0 {
		sb.WriteString("\n## 笔记（人写或确认过的结论）\n")
		for _, n := range b.Notes {
			fmt.Fprintf(&sb, "- [note:%d] (%s) %s\n", n.ID, n.Kind, oneLineText(n.Text, 120))
		}
	}
	if len(b.Facts) > 0 {
		sb.WriteString("\n## 事实（模型从会话里抽的状态，同主题新的会取代旧的）\n")
		for _, f := range b.Facts {
			fmt.Fprintf(&sb, "- [fact:%d] %s：%s\n", f.ID, oneLineText(f.SubjectRaw, 24), oneLineText(f.Claim, 100))
		}
	}
	if len(b.Pages) > 0 {
		sb.WriteString("\n## 页（一段过程/主题的聚合）\n")
		for _, p := range b.Pages {
			fmt.Fprintf(&sb, "- [page:%d] %s：%s\n", p.ID, oneLineText(p.Question, 40), oneLineText(p.ContentMD, 120))
		}
	}
	return store.TruncateUTF8(sb.String(), digestMaterialBytes)
}

// digestMaterial 取窗口内的三层结论。
//
// 为什么按 updated_at / built_at 过滤而不是"按会话时间"：周报问的是"这周库里新增了什么结论"，
// 一条笔记可能是今天从三个月前的会话里提炼出来的 —— 对人有用的是它**落库的时间**。
func digestMaterial(db *store.DB, since int64, project string) digestBundle {
	b := digestBundle{since: since}
	// 笔记：只要会被召回的（accepted/provisional），rejected 与 superseded 是历史噪声
	notes, _ := db.ListNotes(project, "", "", 2000)
	for _, n := range notes {
		if n.UpdatedAt < since {
			continue
		}
		if n.State != "accepted" && n.State != "provisional" && n.State != "pending" {
			continue
		}
		b.Notes = append(b.Notes, n)
	}
	facts, _ := db.ListFacts(project, "", 5000)
	for _, f := range facts {
		if f.BuiltAt < since || f.State != "active" {
			continue
		}
		b.Facts = append(b.Facts, f)
	}
	if pages, err := db.PagesForSync(0); err == nil {
		for _, p := range pages {
			if p.UpdatedAt < since {
				continue
			}
			if project != "" && project != "*" && p.Project != project && p.Project != "*" {
				continue
			}
			b.Pages = append(b.Pages, p)
		}
	}
	// 新的在前：窗口里东西多时，先看最近落的
	sort.SliceStable(b.Notes, func(i, j int) bool { return b.Notes[i].UpdatedAt > b.Notes[j].UpdatedAt })
	return b
}

// digestItem 模型回写的一条归纳。
type digestItem struct {
	Text string   `json:"text"`
	Refs []string `json:"refs"`
}

// importDigest 回写模型归纳：校验引用 → 落成 kind=fact 的笔记。
//
// 校验比事实层还硬：**没有合法引用的归纳一律丢**。一段没人能核对的话进了记忆库，
// 下次召回就会把它当成结论注入，比不写还糟。
func importDigest(db *store.DB, path, fromPath string, bundle digestBundle, project, state string, out io.Writer) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	texts, err := parseDigestOut(f)
	if err != nil {
		return 0, 0, err
	}
	// 允许的 ref 集合 = 这一窗口真的导出过的（模型不能凭空引用别的 id）
	allowed := bundle.refSet()
	limit := digestMaxNotes
	var added, dropped int
	for _, it := range texts {
		if added >= limit {
			break
		}
		text := strings.TrimSpace(it.Text)
		if text == "" || len([]rune(text)) > digestTextMaxRunes {
			dropped++
			continue
		}
		var refs []string
		for _, r := range it.Refs {
			r = strings.TrimSpace(strings.ToLower(r))
			if allowed[r] {
				refs = append(refs, r)
			}
		}
		if len(refs) == 0 {
			dropped++ // 没引用的归纳不要
			continue
		}
		if exists, _ := db.NoteTextExists(text); exists {
			dropped++ // 重跑同一窗口不刷重复
			continue
		}
		tags, _ := json.Marshal(map[string]any{"refs": refs, "digest": true})
		if _, err := db.AddNote(store.Note{
			Project: digestProject(db, refs, project),
			Kind:    "fact",
			State:   state,
			Text:    text,
			Tags:    string(tags),
		}); err != nil {
			return added, dropped, err
		}
		added++
	}
	if err := db.MetaSet(digestLastKey, strconv.FormatInt(store.NowMS(), 10)); err != nil {
		return added, dropped, err
	}
	fmt.Fprintf(out, "周报：落库 %d 条（状态 %s）· 丢弃 %d 条（没合法引用/超长/重复）\n", added, state, dropped)
	if added > 0 && state == "pending" {
		fmt.Fprintf(out, "它们是 pending：mnemo note ls --state pending 看一眼，用 mnemo note state <id> accepted 收下\n")
	}
	return added, dropped, nil
}

// refSet 这一窗口里所有可被引用的 ref。
func (b digestBundle) refSet() map[string]bool {
	out := map[string]bool{}
	for _, n := range b.Notes {
		out[fmt.Sprintf("note:%d", n.ID)] = true
	}
	for _, f := range b.Facts {
		out[fmt.Sprintf("fact:%d", f.ID)] = true
	}
	for _, p := range b.Pages {
		out[fmt.Sprintf("page:%d", p.ID)] = true
	}
	return out
}

// digestProject 归纳的归属项目：引用里最多的那个项目（笔记/事实/页各自的 project）。
//
// 为什么不用"当前目录"：周报是跨项目的，硬绑当前目录会把别的项目的结论写错地方。
func digestProject(db *store.DB, refs []string, fallback string) string {
	count := map[string]int{}
	for _, r := range refs {
		kind, idStr, ok := strings.Cut(r, ":")
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			continue
		}
		switch kind {
		case "note":
			if n := mustNote(db, id); n != nil && n.Project != "" && n.Project != "*" {
				count[n.Project]++
			}
		case "fact":
			if f, err := db.FactByID(id); err == nil && f.Project != "" {
				count[f.Project]++
			}
		case "page":
			if ps, err := db.PagesByIDs([]int64{id}); err == nil {
				if p, ok := ps[id]; ok && p.Project != "" && p.Project != "*" {
					count[p.Project]++
				}
			}
		}
	}
	if fallback != "" && fallback != "*" {
		return fallback
	}
	best, bestN := "*", 0
	for p, n := range count {
		if n > bestN || (n == bestN && p < best) {
			best, bestN = p, n
		}
	}
	return best
}

// mustNote 取一条笔记（取不到返回 nil：引用校验已经保证了存在，这里只是兜底）。
func mustNote(db *store.DB, id int64) *store.Note {
	ns, err := db.NotesByIDs([]int64{id})
	if err != nil {
		return nil
	}
	n, ok := ns[id]
	if !ok {
		return nil
	}
	return &n
}

// parseDigestOut 解析模型输出：{"digest":[…]}，允许 ```json 围栏。
func parseDigestOut(f io.Reader) ([]digestItem, error) {
	var raw strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			Out string `json:"out"`
			OK  *bool  `json:"ok"`
		}
		// 批处理回执 {"id","out"}；也容忍直接把 JSON 数组写在文件里
		if json.Unmarshal([]byte(line), &row) == nil && row.Out != "" {
			if row.OK != nil && !*row.OK {
				continue
			}
			raw.WriteString(row.Out)
			continue
		}
		raw.WriteString(line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	s := strings.TrimSpace(raw.String())
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("结果文件是空的（批处理没写出 out？）")
	}
	var wrap struct {
		Digest []digestItem `json:"digest"`
	}
	if err := json.Unmarshal([]byte(s), &wrap); err == nil {
		return wrap.Digest, nil
	}
	var arr []digestItem
	if err := json.Unmarshal([]byte(s), &arr); err == nil {
		return arr, nil
	}
	return nil, fmt.Errorf("结果不是 {\"digest\":[…]} 结构：%s", tailText(s, 120))
}
