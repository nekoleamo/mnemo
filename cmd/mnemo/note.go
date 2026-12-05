package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/store"
)

// noteCmd 显式记忆（notes）的写入/查看/删除入口。
//
// 为什么需要它：mnemo 只采 pi/claude 的会话 JSONL，语料里**只有"发生过什么"**，
// 没有"定下了什么"。笔记型会话（只有结论、没有过程）正是这一类，人工评测集里 3 条期望会话
// 属于它 —— 检索侧再怎么调也捞不出库里没有的东西，所以先补写入路径。
func noteCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "note",
		Short: "显式记忆（人写/模型提议的短结论）：add / ls / rm / edit / reindex",
	}
	c.AddCommand(noteAddCmd(), noteLsCmd(), noteRmCmd(), noteEditCmd(), noteReindexCmd(), noteImportCmd(),
		noteProposeCmd(), noteAcceptCmd(), noteRejectCmd(), noteReviewCmd(), noteRefineCmd(), noteRepoCmd(),
		noteLinksCmd(), noteDedupeCmd(), noteStateCmd(), noteRelCmd(), noteRelsCmd(),
		noteVerifyCmd(), noteSupersedeCmd(), noteConflictsCmd(), noteQuoteCmd())
	return c
}

func noteAddCmd() *cobra.Command {
	var (
		dbPath   string
		project  string
		kind     string
		state    string
		scope    string
		tags     string
		session  string
		quote    string
		pinned   bool
		quiet    bool
		rels     []string
		evidence string
		why      string
	)
	c := &cobra.Command{
		Use:   `add [--kind decision] [--project X] -- "文本"`,
		Short: "写一条笔记（不带参数时从 stdin 读）",
		Long: `写一条笔记。

kind：decision | convention | gotcha | rejected | todo | fact
project：项目名，'*' 表示全局（默认）

例：
  mnemo note add --kind gotcha --project mnemo -- "沙箱里跑 pnpm build 必失败，改用 go build"
  echo "这件事的结论" | mnemo note add --kind decision`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !store.ValidNoteKind(kind) {
				return fmt.Errorf("--kind %q 不合法，可选 %s", kind, strings.Join(store.NoteKinds, "/"))
			}
			if !store.ValidNoteState(state) {
				return fmt.Errorf("--state %q 不合法，可选 %s", state, strings.Join(store.NoteStates, "/"))
			}
			text := strings.Join(args, " ")
			if strings.TrimSpace(text) == "" {
				raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
				if err != nil {
					return err
				}
				text = strings.TrimSpace(string(raw))
			}
			if text == "" {
				return errors.New("笔记内容为空（参数或 stdin 都给一个）")
			}
			// 关系参数先校验：给了 --rel 却没给 --evidence 就不要写库（宁可不写，不可猜）；
			// 也不能“先写笔记再报错关系”—— 那会留下一条看起来写了、实际没关系的记录。
			parsed, err := parseNoteRelArgs(rels)
			if err != nil {
				return err
			}
			if len(parsed) > 0 && strings.TrimSpace(evidence) == "" {
				return errors.New("--rel 必须配 --evidence：没有证据的关系一律不写（写结论的时候证据就在手里）")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			// --scope repo：先确认在仓库里，再写库（否则"库写了、文件没写成"会留下版本不对的两份）
			var repoRoot string
			if scope == "repo" {
				wd, err := os.Getwd()
				if err != nil {
					return err
				}
				if repoRoot = store.RepoRoot(wd); repoRoot == "" {
					return fmt.Errorf("--scope repo 需要当前目录在 git 仓库里（%s 向上找不到 .git）", wd)
				}
				if project == "*" {
					project = repoRoot // 仓库记忆天然属于这个仓库
				}
			}
			id, err := db.AddNote(store.Note{
				Project: project, Scope: scope, Kind: kind, State: state,
				Text: text, Tags: tags, Pinned: pinned, SourceSession: session, Quote: quote,
			})
			if err != nil {
				return err
			}
			if !quiet {
				fmt.Fprintf(cmd.OutOrStdout(), "笔记 #%d 已写入（%s / %s / %s）\n", id, project, kind, state)
			}
			// 声明边：失败不回滚笔记（笔记本身已经落库），但必须说清楚哪条没写进去。
			for _, r := range parsed {
				created, err := db.DeclareNoteRel(store.NoteRel{
					Src: id, Dst: r.dst, Kind: r.kind, Evidence: evidence, Why: why,
				})
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "✗ 关系 #%d -%s-> #%d 未写入: %v\n", id, r.kind, r.dst, err)
					continue
				}
				if !quiet {
					verb := "已改写"
					if created {
						verb = "已声明"
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s #%d -%s-> #%d\n", verb, id, r.kind, r.dst)
					if r.kind == "supersedes" {
						fmt.Fprintf(cmd.OutOrStdout(), "  （#%d 已标为 superseded，不再进召回）\n", r.dst)
					}
				}
			}
			// 没声明关系时回显候选：把“想关系”降成“从 3 个里选”
			// （本仓库实测：零模型候选在前，改写/选择的效果远好于让模型从零生成）。
			if len(parsed) == 0 && !quiet {
				if cands, err := db.NoteRelCandidates(id, 3); err == nil && len(cands) > 0 {
					var parts []string
					for _, c := range cands {
						parts = append(parts, fmt.Sprintf("#%d(%.2f)", c.Dst, c.Weight))
					}
					fmt.Fprintf(cmd.OutOrStdout(), "候选关系目标：%s —— 要声明就 `mnemo note rel %d <kind> <id> --evidence \"…\"`\n",
						strings.Join(parts, " "), id)
				}
			}
			if scope == "repo" {
				added, err := store.AppendRepoNote(store.RepoMemoryPath(repoRoot), store.RepoNote{
					Kind: kind, Text: text, Tags: splitComma(tags),
				})
				if err != nil {
					return fmt.Errorf("写仓库记忆: %w", err)
				}
				if changed, err := store.EnsureUnionAttr(repoRoot); err == nil && changed && !quiet {
					fmt.Fprintf(cmd.OutOrStdout(), "已给 .gitattributes 加 `%s/%s merge=union`（两个分支各自追加后合并才不冲突）\n",
						store.RepoDirName, store.RepoMemoryFile)
				}
				if !quiet {
					if added {
						fmt.Fprintf(cmd.OutOrStdout(), "仓库记忆：%s（可提交）\n", store.RepoMemoryPath(repoRoot))
					} else {
						fmt.Fprintf(cmd.OutOrStdout(), "仓库记忆里已有同一条（未重复写）\n")
					}
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&project, "project", "*", "项目名（'*' = 全局）")
	c.Flags().StringVar(&kind, "kind", "fact", "笔记类型："+strings.Join(store.NoteKinds, "|"))
	c.Flags().StringVar(&state, "state", "accepted", "状态："+strings.Join(store.NoteStates, "|"))
	c.Flags().StringVar(&scope, "scope", "local", "作用域：local|repo|global")
	c.Flags().StringVar(&tags, "tag", "", "逗号分隔的标签")
	c.Flags().StringVar(&session, "session", "", "来源会话 id（可选）")
	c.Flags().StringVar(&quote, "quote", "", "来源引文（逐字那句原话）：accept 时据此核验结论没被抽歪")
	c.Flags().BoolVar(&pinned, "pinned", false, "标记为人工编辑（模型不得覆盖）")
	c.Flags().BoolVar(&quiet, "quiet", false, "不打印确认行（含候选）")
	c.Flags().StringArrayVar(&rels, "rel", nil, "声明关系 kind:id（可重复）：supersedes|contradicts|depends_on|derived_from|related")
	c.Flags().StringVar(&evidence, "evidence", "", "关系证据（给 --rel 时必填）")
	c.Flags().StringVar(&why, "why", "", "关系理由（显示用）")
	return c
}

func noteLsCmd() *cobra.Command {
	var (
		dbPath  string
		project string
		kind    string
		state   string
		limit   int
		jsonOut bool
		at      string
	)
	c := &cobra.Command{
		Use:   "ls",
		Short: "列出笔记（默认最近 50 条）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 只读命令：库不存在要报错，别顺手建空库（见 openDBReadOnly 注释）。
			db, err := openDBReadOnly(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var notes []store.Note
			if at != "" && state != "" {
				return fmt.Errorf("--at 与 --state 是两套口径（当时生效 vs 现在的状态），只能给一个")
			}
			if at != "" {
				// 双时间轴：回答"那时我们是怎么定的"（与 facts 的 --at 同一套口径）。
				t, perr := parseAtTime(at)
				if perr != nil {
					return perr
				}
				notes, err = db.ListNotesAt(t, project, kind, limit)
			} else {
				notes, err = db.ListNotes(project, kind, state, limit)
			}
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				// 空集要输出 []，不是 null：GUI 与脚本都按数组解，null 会炸。
				if notes == nil {
					notes = []store.Note{}
				}
				return json.NewEncoder(out).Encode(notes)
			}
			if len(notes) == 0 {
				fmt.Fprintln(out, "（没有笔记）")
				return nil
			}
			for _, n := range notes {
				flag := ""
				if n.Pinned {
					flag = " 📌"
				}
				fmt.Fprintf(out, "#%d %s %s/%s %s%s  %s\n", n.ID, n.Project, n.Kind, n.State,
					agoText(n.UpdatedAt), flag, oneLine(n.Text, 120))
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&project, "project", "", "只看某个项目")
	c.Flags().StringVar(&kind, "kind", "", "只看某个类型")
	c.Flags().StringVar(&state, "state", "", "只看某个状态")
	c.Flags().IntVar(&limit, "limit", 50, "条数上限")
	c.Flags().StringVar(&at, "at", "", "看某个时刻**当时生效**的结论（2026-11 / 2026-11-20）；与 --state 互斥")
	c.Flags().BoolVar(&jsonOut, "json", false, "输出 JSON 数组（[]store.Note）")
	return c
}

func noteRmCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "rm <id> [id...]",
		Short: "删除笔记（硬删）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			for _, a := range args {
				id, err := strconv.ParseInt(a, 10, 64)
				if err != nil {
					return fmt.Errorf("%q 不是笔记 id", a)
				}
				ok, err := db.DeleteNote(id)
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintf(cmd.ErrOrStderr(), "笔记 #%d 不存在\n", id)
					continue
				}
				fmt.Fprintf(out, "笔记 #%d 已删除\n", id)
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

func noteEditCmd() *cobra.Command {
	var (
		dbPath     string
		kind       string
		state      string
		project    string
		pinned     string
		superseded int64
		quote      string
	)
	c := &cobra.Command{
		Use:   `edit <id> [--kind K] [--state S] [--pinned=1|0] [--superseded-by N] -- "新文本"`,
		Short: "改一条笔记的文本/类型/状态/置顶/被谁取代（改文本会重算 bigram 与两张 FTS）",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("%q 不是笔记 id", args[0])
			}
			text := strings.Join(args[1:], " ")
			if kind != "" && !store.ValidNoteKind(kind) {
				return fmt.Errorf("--kind %q 不合法", kind)
			}
			if state != "" && !store.ValidNoteState(state) {
				return fmt.Errorf("--state %q 不合法", state)
			}
			var pin *bool
			switch pinned {
			case "":
			case "1", "true":
				v := true
				pin = &v
			case "0", "false":
				v := false
				pin = &v
			default:
				return fmt.Errorf("--pinned 只能是 1/0（拿到 %q）", pinned)
			}
			// superseded-by 用 -1 之外的值才改；0 表示"撤销取代关系"
			var sup *int64
			if cmd.Flags().Changed("superseded-by") {
				sup = &superseded
			}
			var q *string
			if cmd.Flags().Changed("quote") {
				q = &quote
			}
			if text == "" && kind == "" && state == "" && project == "" && pin == nil && sup == nil && q == nil {
				return errors.New("没有要改的字段（给文本或 --kind/--state/--project/--pinned/--superseded-by/--quote）")
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			ok, err := db.UpdateNote(id, store.NotePatch{Text: text, Kind: kind, State: state, Project: project,
				Pinned: pin, SupersededBy: sup, Quote: q})
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("笔记 #%d 不存在", id)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "笔记 #%d 已更新\n", id)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&kind, "kind", "", "新类型")
	c.Flags().StringVar(&state, "state", "", "新状态")
	c.Flags().StringVar(&project, "project", "", "新项目名")
	c.Flags().StringVar(&pinned, "pinned", "", "置顶标记：1 = 人工编辑（模型不得覆盖）")
	c.Flags().Int64Var(&superseded, "superseded-by", 0, "被哪条笔记取代（会自动把 state 设成 superseded；0 = 撤销）")
	c.Flags().StringVar(&quote, "quote", "", "来源引文（逐字那句原话；空串 = 清掉）")
	return c
}

func noteReindexCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "reindex",
		Short: "重算全部笔记的 bigram（手工 SQL 改过表、或从备份搬回来后用）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			n, err := db.ReindexNotes()
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "重算 %d 条笔记的 bigram\n", n)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	return c
}

// currentProject 决定"当前项目"给笔记排序用：显式 flag > MNEMO_PROJECT > 当前目录名。
//
// 为什么不猜 git 仓库名：笔记的 project 是手填的短名（mnemo / pi / agent），
// 目录名是最接近又最稳定的来源；猜不到就是空串（recall 侧不做任何降权）。
func currentProject(flag string) string {
	if p := strings.TrimSpace(flag); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("MNEMO_PROJECT")); p != "" {
		return p
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return projectName(wd)
}

// noteImportCmd 批量导入笔记（JSONL，一行一条）。
//
// 为什么要它：迁移时的第一步不是改召回，而是**补语料** —— 那批历史里最有价值的 50 条
// 笔记（`notes.jsonl`，字段只有 ts/project/text）在 mnemo 里
// 一条都没有，人工评测集里就有 3 条期望会话属于这类数据。手抄 50 条既慢又容易漏。
//
// 兼容两种行格式：老式的 `{"ts":"RFC3339","project":"x","text":"…"}`，
// 以及 mnemo 自己的 `{"created_at":ms,"project":"x","text":"…","kind":"decision"}`。
func noteImportCmd() *cobra.Command {
	var (
		dbPath   string
		path     string
		tag      string
		kind     string
		scope    string
		dryRun   bool
		maxRows  int
		maxBytes int
	)
	c := &cobra.Command{
		Use:   "import --jsonl <file>",
		Short: "从 JSONL 批量导入笔记（按正文去重；ts/project/text 三字段的老格式可直接用）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if path == "" {
				return errors.New("--jsonl 必填（一行一个 {ts,project,text}）")
			}
			rows, err := readNoteJSONL(path)
			if err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			existing, err := db.NoteTextSet()
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			var added, dup, empty, bad int
			for i, r := range rows {
				if maxRows > 0 && added >= maxRows {
					break
				}
				text := strings.TrimSpace(r.Text)
				switch {
				case text == "":
					empty++
					continue
				case maxBytes > 0 && len(text) > maxBytes:
					// 笔记是"一句结论"，不是状态汇报：那批历史里最长 2.3 KB 的整段
					// 一旦进库，余弦对单字查询只有 0.05，和随机串的噪声分不开（实测）。
					// 所以导入时按上限截断，宁可少一点上下文，也不让长文污染笔记语料。
					text = store.TruncateUTF8(text, maxBytes) + "…"
				}
				if _, ok := existing[text]; ok {
					dup++
					continue
				}
				k := kind
				if k == "auto" {
					k = inferNoteKind(text)
				}
				if !store.ValidNoteKind(k) {
					return fmt.Errorf("第 %d 行 kind %q 不合法", i+1, k)
				}
				if dryRun {
					fmt.Fprintf(out, "（干跑）#%d %s / %s | %s\n", i+1, normalizeNoteProject(r.Project), k, oneLine(text, 60))
					added++
					continue
				}
				if _, err := db.AddNote(store.Note{
					Project: normalizeNoteProject(r.Project), Scope: scope, Kind: k, State: "accepted",
					Text: text, Tags: tag, CreatedAt: r.CreatedAt,
				}); err != nil {
					bad++
					fmt.Fprintf(cmd.ErrOrStderr(), "第 %d 行导入失败：%v\n", i+1, err)
					continue
				}
				existing[text] = struct{}{}
				added++
			}
			verb := "导入"
			if dryRun {
				verb = "可导入"
			}
			fmt.Fprintf(out, "%s %d 条（跳过重复 %d、空文本 %d、失败 %d）\n", verb, added, dup, empty, bad)
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&path, "jsonl", "", "JSONL 文件（一行一条）")
	c.Flags().StringVar(&tag, "tag", "", "给导入的笔记打一个标签（如 import-2026-11，便于以后整批识别）")
	c.Flags().StringVar(&kind, "kind", "fact", "类型：fact|auto|decision|convention|gotcha|rejected|todo（auto = 按关键词猜）")
	c.Flags().StringVar(&scope, "scope", "local", "作用域：local|repo|global")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "只打印将要导入的内容，不写库")
	c.Flags().IntVar(&maxRows, "max", 0, "最多导入多少条（0 = 全部）")
	c.Flags().IntVar(&maxBytes, "max-bytes", 800, "单条正文上限字节（0 = 不截断；笔记是短结论，长文会污染笔记语料）")
	return c
}

// noteImportRow 一行导入数据（两种来源格式的并集）。
type noteImportRow struct {
	Text      string
	Project   string
	CreatedAt int64
	Kind      string
	TS        string `json:"ts"`
	Created   int64  `json:"created_at"`
}

func readNoteJSONL(path string) ([]noteImportRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	var out []noteImportRow
	var bad int
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r noteImportRow
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			bad++
			continue
		}
		if r.Created != 0 {
			r.CreatedAt = r.Created
		} else if r.TS != "" {
			if t, err := time.Parse(time.RFC3339Nano, r.TS); err == nil {
				r.CreatedAt = t.UnixMilli()
			}
		}
		if r.CreatedAt == 0 {
			r.CreatedAt = store.NowMS()
		}
		out = append(out, r)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if bad > 0 && len(out) == 0 {
		return nil, fmt.Errorf("%s 里 %d 行都解析不了（期望一行一条 JSON）", path, bad)
	}
	return out, nil
}

// normalizeNoteProject 把混杂的 project 归一成短名。
// 实测那 50 条里 project 有 'acme'、'Users/acme/Documents/Working/mnemo'、
// 'agent/harness' 等混杂写法；召回的项目偏向按目录名比对，所以路径形态取最后一段。
func normalizeNoteProject(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "*"
	}
	p = strings.TrimRight(p, "/\\")
	if i := strings.LastIndexAny(p, "/\\"); i >= 0 && i+1 < len(p) {
		p = p[i+1:]
	}
	return p
}

// inferNoteKind 零模型的关键词猜类型（--kind auto 用）。
// 只做很保守的判定：猜错的唯一代价是列表分类不好看，召回不看 kind。
func inferNoteKind(text string) string {
	switch {
	case strings.Contains(text, "不要") || strings.Contains(text, "禁止") || strings.Contains(text, "别"):
		return "rejected"
	case strings.Contains(text, "必须") || strings.Contains(text, "只能") ||
		strings.Contains(text, "优先") || strings.Contains(text, "一律"):
		return "convention"
	case strings.Contains(text, "踩坑") || strings.Contains(text, "失败") || strings.Contains(text, "报错"):
		return "gotcha"
	case strings.Contains(text, "决定") || strings.Contains(text, "改为") || strings.Contains(text, "换成"):
		return "decision"
	}
	return "fact"
}

// parseAtTime 解析 `--at`：支持 `YYYY-MM`（取该月最后一刻）与 `YYYY-MM-DD`。
//
// 为什么只这两种：这是给人回答"上个月我们是怎么定的"用的；`7d` 那种相对时间属于
// `--since` 的语义（一个往前数的窗口），混进来只会让"那时生效"变得含糊。
func parseAtTime(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if t, err := time.ParseInLocation("2006-01", s, time.Local); err == nil {
		return t.AddDate(0, 1, 0).Add(-time.Millisecond).UnixMilli(), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t.Add(24*time.Hour - time.Millisecond).UnixMilli(), nil
	}
	return 0, fmt.Errorf("--at 要写成 2026-11 或 2026-11-20（拿到 %q）", s)
}
