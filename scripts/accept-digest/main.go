// 周报归纳（mnemo digest）的验收台。
//
// 为什么这样验：周报"好不好"没法用单测证明（结构对了也可能全是废话）。这里造一周的真实结论
// （笔记/事实/页），再手写一份"人工周报"当基线，跑真模型后量**要点覆盖率**：
// 一条人工要点算命中，要求模型输出里有一条既引用了支撑它的笔记、又在文字上讲了同一件事。
//
// 用法见 scripts/accept-digest/run.sh。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

const acceptProject = "accept-digest"

// theme 一周里的一个主题：几条笔记 + 一条事实 + 一张页（有就写）。
type theme struct {
	Name   string
	Notes  []string // 笔记正文（第 1 条当"主结论"，人工要点就引用它）
	Fact   string   // 事实 claim（空 = 不写）
	FactS  string   // 事实 subject
	PageQ  string   // 页标题（空 = 不写）
	PageMD string
}

func themes() []theme {
	return []theme{
		{
			Name: "沙箱执行",
			Notes: []string{
				"目标代码一律走 local/sandbox-run.sh 执行，不直跑宿主",
				"沙箱用 seatbelt，构建和测试都必须在沙箱里跑",
			},
			Fact: "目标代码必须走 local/sandbox-run.sh", FactS: "沙箱执行",
			PageQ: "为什么沙箱执行改成 sandbox-run.sh", PageMD: "宿主直跑会把构建产物写进工作树，且 npm 脚本能读到凭据",
		},
		{
			Name: "事实层",
			Notes: []string{
				"事实层加了四种结局（add/update/delete/noop），delete 只写 invalid_at 不硬删",
				"事实的 valid_at 取会话开始时间，回填历史不再盖掉新结论",
			},
			Fact: "事实层用四种结局判定写入", FactS: "事实层写入",
		},
		{
			Name: "构建工具",
			Notes: []string{
				"构建工具从 webpack5 改到 vite3，gulp 任务全部废弃",
				"CI 的构建步骤用 pnpm build --frozen-lockfile，本地不加这个参数",
			},
			Fact: "构建工具改用 vite3", FactS: "构建工具",
		},
		{
			Name: "召回",
			Notes: []string{
				"引用链 1-hop 传播实测各套集零变化，保持默认关",
				"注入预算从 800 上调到 1200（干净口径 +2/+2/+2）",
			},
			Fact: "1-hop 传播默认关", FactS: "引用链",
		},
		{
			Name: "笔记边",
			Notes: []string{
				"笔记边加了 contradicts（结论相反）由模型判，判过的写 compatible 不再重问",
				"一对笔记在 note links 里只出现一行，related 直接原地升级",
			},
			Fact: "contradicts 边由模型离线判", FactS: "笔记边",
		},
	}
}

// expect 人工周报的要点：Ref 是支撑它的笔记/事实/页 id（seed 时填）。
type expect struct {
	Text string
	Refs []string
}

func seed(dbPath string) ([]expect, error) {
	db, err := store.Open(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	now := store.NowMS()
	var exp []expect
	for _, th := range themes() {
		var refs []string
		for i, text := range th.Notes {
			id, err := db.AddNote(store.Note{Project: acceptProject, Kind: "decision", State: "accepted", Text: text})
			if err != nil {
				return nil, err
			}
			if i == 0 {
				refs = append(refs, fmt.Sprintf("note:%d", id))
			}
		}
		if th.Fact != "" {
			if _, _, _, err := db.UpsertFacts([]store.Fact{{
				Project: acceptProject, Subject: th.FactS, Claim: th.Fact,
				BuiltAt: now, ValidAt: now,
			}}); err != nil {
				return nil, err
			}
			if facts, err := db.ListFacts(acceptProject, "", 100); err == nil {
				for _, f := range facts {
					if f.Subject == strings.ToLower(th.FactS) || f.SubjectRaw == th.FactS {
						refs = append(refs, fmt.Sprintf("fact:%d", f.ID))
					}
				}
			}
		}
		if th.PageQ != "" {
			if pid, err := db.AddPage(store.Page{Project: acceptProject, Question: th.PageQ,
				ContentMD: th.PageMD, Source: "manual"}); err == nil {
				refs = append(refs, fmt.Sprintf("page:%d", pid))
			}
		}
		// 主要点：正文 + 所有能支撑它的 ref（笔记/事实/页都算 —— 模型引用其中任意一个都算命中）
		exp = append(exp, expect{Text: th.Notes[0], Refs: refs})
	}
	// 第二个人工要点：每个主题的"具体口径"也算一条（周报里经常分开写）
	for _, th := range themes() {
		if len(th.Notes) > 1 {
			notes, _ := db.ListNotes(acceptProject, "", "", 100)
			for _, n := range notes {
				if n.Text == th.Notes[1] {
					exp = append(exp, expect{Text: th.Notes[1], Refs: []string{fmt.Sprintf("note:%d", n.ID)}})
				}
			}
		}
	}
	fmt.Printf("已写入 %d 个主题（%d 条笔记 / %d 条事实），人工周报 %d 条要点\n",
		len(themes()), countNotes(db), countFacts(db), len(exp))
	return exp, nil
}

func countNotes(db *store.DB) int {
	ns, _ := db.ListNotes(acceptProject, "", "", 500)
	return len(ns)
}

func countFacts(db *store.DB) int {
	fs, _ := db.ListFacts(acceptProject, "", 500)
	return len(fs)
}

// bigrams 中文 2-gram（与召回侧同一套，粗匹配够用）。
func bigrams(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, b := range strings.Fields(store.Bigrams(store.Normalize(s))) {
		out[b] = struct{}{}
	}
	return out
}

func covers(got, want string) float64 {
	w := bigrams(want)
	if len(w) == 0 {
		return 0
	}
	h := bigrams(got)
	hit := 0
	for b := range w {
		if _, ok := h[b]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(w))
}

func score(dbPath string, exp []expect) error {
	db, err := store.OpenRead(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	notes, err := db.ListNotes(acceptProject, "fact", "", 50)
	if err != nil {
		return err
	}
	// 只算这一轮产出的（带 digest 标记的）
	type item struct {
		text string
		refs []string
	}
	var items []item
	for _, n := range notes {
		if !strings.Contains(n.Tags, `"digest":true`) {
			continue
		}
		items = append(items, item{text: n.Text, refs: parseRefs(n.Tags)})
	}
	if len(items) == 0 {
		fmt.Println("✗ 一条归纳都没落库（模型返回空数组，或者全被引用校验丢了）")
		return fmt.Errorf("没有产出")
	}
	hit := 0
	for _, e := range exp {
		ok := false
		for _, it := range items {
			if !sharesRef(it.refs, e.Refs) {
				continue
			}
			if covers(it.text, e.Text) >= 0.5 || covers(e.Text, it.text) >= 0.5 {
				ok = true
				break
			}
		}
		if ok {
			hit++
			fmt.Printf("✓ 要点  %s\n", e.Text)
		} else {
			fmt.Printf("✗ 漏掉  %s（支撑：%v）\n", e.Text, e.Refs)
		}
	}
	// 结构检查：每条必须有合法引用（import 侧已挡，这里再确认一次）
	bad := 0
	for _, it := range items {
		if len(it.refs) == 0 {
			bad++
		}
	}
	rate := float64(hit) * 100 / float64(len(exp))
	fmt.Printf("\n覆盖率 %d/%d（%.1f%%，要求 ≥70%%）· 落库 %d 条 · 无引用 %d 条\n",
		hit, len(exp), rate, len(items), bad)
	if rate < 70 || bad > 0 {
		fmt.Println("结论：不达标")
		return fmt.Errorf("验收不达标：覆盖率 %.1f%%，无引用 %d 条", rate, bad)
	}
	fmt.Println("结论：达标")
	return nil
}

// parseRefs 从 tags_json 里取 refs。
func parseRefs(tags string) []string {
	i := strings.Index(tags, `"refs":[`)
	if i < 0 {
		return nil
	}
	rest := tags[i+len(`"refs":[`):]
	j := strings.Index(rest, "]")
	if j < 0 {
		return nil
	}
	var out []string
	for _, p := range strings.Split(rest[:j], ",") {
		s := strings.Trim(strings.TrimSpace(p), `"`)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func sharesRef(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func main() {
	fs := flag.NewFlagSet("accept-digest", flag.ExitOnError)
	dbPath := fs.String("db", filepath.Join(os.TempDir(), "accept-digest", "mnemo.db"), "库路径")
	doSeed := fs.Bool("seed", false, "造一周的结论")
	doScore := fs.Bool("score", false, "打分")
	expPath := fs.String("expect", "", "人工要点文件（-seed 写，-score 读）")
	_ = fs.Parse(os.Args[1:])
	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	switch {
	case *doSeed:
		exp, err := seed(*dbPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "失败："+err.Error())
			os.Exit(1)
		}
		if *expPath != "" {
			if err := writeExpect(*expPath, exp); err != nil {
				fmt.Fprintln(os.Stderr, "失败："+err.Error())
				os.Exit(1)
			}
		}
	case *doScore:
		exp, err := readExpect(*expPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "失败："+err.Error())
			os.Exit(1)
		}
		if err := score(*dbPath, exp); err != nil {
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "用法：-seed / -score，都要 -expect <文件>")
		os.Exit(2)
	}
}

func writeExpect(path string, exp []expect) error {
	var sb strings.Builder
	sort.SliceStable(exp, func(i, j int) bool { return exp[i].Text < exp[j].Text })
	for _, e := range exp {
		fmt.Fprintf(&sb, "%s\t%s\n", strings.Join(e.Refs, ","), e.Text)
	}
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}

func readExpect(path string) ([]expect, error) {
	if path == "" {
		return nil, fmt.Errorf("-score 需要 -expect <文件>（-seed 时生成）")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []expect
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		refs, text, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		out = append(out, expect{Text: text, Refs: strings.Split(refs, ",")})
	}
	return out, nil
}
