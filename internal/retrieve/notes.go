package retrieve

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/nekoleamo/mnemo/internal/store"

	// 别名 proj：这些函数有个同名的 `project string` 参数（查询用的项目名）
	proj "github.com/nekoleamo/mnemo/internal/project"
)

// notePrefix 笔记在召回结果里的伪会话 ID 前缀。
// 为什么复用会话级排序：笔记只有几百条，而聚合/排序/预算裁剪那一整套已经写好了；
// `note:<id>` 又天然不会与真实会话 ID 撞。
const notePrefix = "note:"

// NoteSessionID 笔记 id → 伪会话 ID（渲染/测试共用）。
func NoteSessionID(id int64) string { return notePrefix + strconv.FormatInt(id, 10) }

// noteID 伪会话 ID → 笔记 id（不是笔记返回 0）。
func noteID(sid string) int64 {
	if !strings.HasPrefix(sid, notePrefix) {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(sid, notePrefix), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// 笔记路的默认权重与打分口径。
//
// 打分是 **余弦 × w**（见 noteScore），不是事件路那套 1/(k+rank)：
// 实测同一批查询下，两路 FTS 名次分最高只有 0.0098，在 17.5 万事件的库里被事件会话完全压住
// （notes-20 hit@1 = 0）。
//
// 扫参（62 条笔记，含批量导入的历史笔记）：
//
//	0.20 → notes-20 7/9/9，950 集 859/887/895，交叉 67/69/69
//	0.25 → notes-20 9/9/10，950 集 857/885/894，复述 13/21/34，人工 5/7/12，交叉 67/68/68（**默认**）
//	0.30 → notes-20 9/10/10，950 集 853/885/892（笔记开始顶掉精确命中）
//
// **2026-11-24 二次校准：0.25 → 0.4 + 标识符降权。**
// 起因是一次归因：某个"为什么下线了"的问题答案就在 note 里，
// 但 0.25 下它排到 30 名之外（余弦 0.10×0.25=0.025，打不过事件会话的 0.03~0.06）。
// 直接提权重会把精确集 hit@1 打掉 18 条 —— 全是"路径/命令"类查询被笔记抢了第一。
// 所以配一条针对性规则 `hasIdentToken`（查询里有像路径/标识符的 token → 笔记整体 ×0.35）：
//
// 口径：paraphrase-60 这一列是 n=60 的旧口径（docs/实测与基线.md 的 n=28 基线另算，别混比）。
//
//	w=0.25（旧）              notes-20 9/9/10 · 950 857/885/894 · 交叉 67/68/68 · 复述 13/21/34
//	w=0.40 + 标识符降权（新）  notes-20 **10/10/10** · 950 **859/887/895** · 交叉 **68/69/69** · 复述 12/21/34
//	                          pro 档 notes-20 也从 8/8/9 → **10/10/10**
//
// 代价只剩复述集 @1 −1；换来的"笔记救回答案型问题"是 base 档唯一还剩的零模型杠杆。
const noteDefaultW = 0.4

// noteMinCosine 进结果的余弦下限（第二道闸：兜"像人话但说的不是这件事"的查询）。
const noteMinCosine = 0.06

// noteProvisionalW provisional 笔记的权重系数。
//
// 为什么是 0.5：机器自动接受的笔记只能算"半个证据"——它靠标记词命中，脱离上下文
// 有时"对但不完整"。减半后它能被打对了一半的查询召回，但抢不过人确认过的结论与精确词法命中。
const noteProvisionalW = 0.5

// noteHits 笔记路：查询命中 notes_fts / notes_cjk 的笔记 id 与得分。
//
// 两段式与事件路一致：先用 FTS 取有界候选（几百条笔记也要能扩到几万条），
// 再在 Go 侧算覆盖率 —— FTS 只负责"哪几条沾边"，打多少分由覆盖率决定。
//
// 只召回 state='accepted' 且未被取代的笔记：superseded 的是"这条结论已经过期"，
// 把它塞回上下文比不召回更糟。
func (r *Recaller) noteHits(ctx context.Context, norm, project string, lexicalCands int, relaxed bool) map[string]float64 {
	out := map[string]float64{}
	w := envFloat("MNEMO_PRIOR_NOTE", noteDefaultW)
	if w == 0 || norm == "" {
		return out
	}
	// 随机串（`zzq4d65822107fcfd52不存在的词`）切出来的高频 2 字块会撞上任何短笔记，
	// 实测把 950 集的假阳性从 0 顶到 50。合成问 / LSA / 向量三条路用的是同一道门。
	if envInt("MNEMO_NOTE_GATE", 1) == 1 && !r.synthEligibleRelaxed(norm, relaxed) {
		return out
	}
	qtokens := queryTokens(norm)
	if len(qtokens) == 0 {
		return out
	}
	ids, err := r.noteCandidates(ctx, norm)
	if err != nil || len(ids) == 0 {
		return out
	}
	notes, err := r.db.NotesByIDs(ids)
	if err != nil {
		return out
	}
	// 项目偏向：同项目（或全局 '*'）的笔记保持原分，其它项目的**降权不隐藏**。
	// 为什么不硬过滤：项目名是手填的，写错一个字母就会把对的笔记静默藏掉；
	// 而笔记总共才几十上百条，降权已经足够让"这个项目的结论"排在前面。
	off := envFloat("MNEMO_NOTE_OFFPROJECT", 0.75)
	if project != "" && !r.hasNoteProject(ctx, project) {
		// 猜错的项目名（比如 MCP 进程的 cwd 不在任何项目里）不做降权：
		// 拿一个库里不存在的项目名去压低所有笔记，等于随机藏东西。
		project = ""
	}
	// 笔记回答的是"我们定过什么"，**不该抢"这个路径/这条命令在哪"**。
	// 实测：把权重提到 0.4 能把"上下文服务为什么下线"这类问题救回来（note 从 >30 名进到 6 名），
	// 但精确集 hit@1 掉 18 条 —— 全是带路径/标识符的查询被笔记抢了第一名。
	// 所以查询里出现"像路径/标识符"的 token 时，笔记整体降权。
	identPenalty := envFloat("MNEMO_NOTE_IDENT", 0.35)
	if identPenalty != 1 && hasIdentToken(norm) {
		w *= identPenalty
	}
	minCos := envFloat("MNEMO_NOTE_MIN", noteMinCosine)
	// 结论年龄（A2 age 变体，默认 0 = 关）：让"很久没动过的结论"退一步。
	//
	// 与 orphan 降权是**两个独立信号**：孤儿是"源头没了"（确定性的坏），年龄是"没人再确认过"
	// （不确定性的弱信号）。为什么用 updatedAt 而不是 createdAt：改写/复核会刷 updatedAt，
	// 而"改写本身就是一次复核"（`note review` 的 y 不改库，改写才刷新） —— 拿 created_at 会把
	// 一条刚用 `note edit` 确认过的老结论当成过期。
	//
	// 引脚（pinned）不降：置顶是人明确说过"这条比年龄重要"。
	ageW := envFloat("MNEMO_NOTE_AGE_W", 0)
	ageHalfDays := envFloat("MNEMO_NOTE_AGE_HALF", 180)
	if ageHalfDays <= 0 {
		ageHalfDays = 180
	}
	// 衰减锚点（P2，`MNEMO_DECAY_ANCHOR`）：默认 updated_at（与历史一致）；
	// verified_at = 拿"上次核验通过的时间"当年龄（verified_at = 0 未核验时回退 updated_at）。
	decayAnchor := envStr("MNEMO_DECAY_ANCHOR", "updated_at")
	nowMS := store.NowMS()
	// 先算全候选的分数（**不过滤**）：关系通道要拿“过了 FTS 但没过 minCos”的那些当源，
	// 否则“源在候选里但分数很低”的场景全都被过滤掉了（那正是关系该救的一类）。
	raw := make(map[int64]float64, len(notes))
	for id, n := range notes {
		_, cos := noteScore(qtokens, ftsTokens(store.NoteBigram(n.Text)))
		score := w * cos
		// 结论可信度（默认 0.5 = 半数降权，2026-12-04 定档）：来源会话已经不在的笔记（`note verify` 的 orphan）
		// 信一半。依据是"来源没了 → 这条结论无从核对"，而错误记忆最坏的地方正是它
		// 以"真值"形态参与召回。为什么不是 0（直接丢）：孤儿往往还有用（结论本身对、只是原话找不回来了），
		// 掷掉是拿"核不了"当"错了"；而 0.5 只让它不抢第一名。
		if ow := envFloat("MNEMO_NOTE_ORPHAN_W", 0.5); ow != 1 && r.isOrphanNote(id) {
			if ow <= 0 {
				continue // 0 = 完全不要（不是"分数为 0 但还占一个候选位"）
			}
			score *= ow
		}
		if n.State == "provisional" {
			score *= noteProvisionalW
		}
		if ageW > 0 && ageW <= 1 && !n.Pinned {
			anchor := decayAnchorMS(n, decayAnchor)
			if anchor > 0 {
				ageDays := float64(nowMS-anchor) / 86400000
				if ageDays > 0 {
					fresh := math.Pow(0.5, ageDays/ageHalfDays) // 半衰期：过 ageHalfDays 天剩一半
					score *= (1 - ageW) + ageW*fresh
				}
			}
		}
		if project != "" && !proj.Same(n.Project, project) && n.Project != "*" && off != 1 {
			score *= off
		}
		// 加法偏向（`MNEMO_NOTE_PROJ_BONUS`，默认 0 = 关）：同项目笔记**加分**而不是把别的项目**减分**。
		// 为什么两种都留：乘法降权会让"明显更对的跨项目笔记"也输给"刚好同项目的平庸笔记"；
		// 加法则只在两者分数接近时改变名次。判据见 bench-tuning §124（notes-crossproj 集）。
		if b := envFloat("MNEMO_NOTE_PROJ_BONUS", 0); b > 0 && project != "" && proj.Same(n.Project, project) {
			score += b
		}
		// importance 进排序（默认 0 = 只做同分 tie-break，现状不变）。
		//
		// 为什么默认关：importance 是零模型规则算出来的（kind 基础分 + 人工编辑加成），
		// 它没有被任何评测集证明"排序该听它的" —— 直接乘进分数等于拿主观标签换客观指标。
		// 开关存在是为了**能量**：`MNEMO_PRIOR_IMPORTANCE=w` 时分数乘 (1-w)+w·importance，
		// w=1 就是完全按 importance 缩放。全量评测集量过不赚钱就永远保持 0。
		if iw := envFloat("MNEMO_PRIOR_IMPORTANCE", 0); iw > 0 && iw <= 1 {
			imp := n.Importance
			if imp <= 0 {
				imp = 0.5 // 老笔记（v12 之前）没写过这列：按中性处理，别当成"完全不重要"
			}
			score *= (1 - iw) + iw*imp
		}
		raw[id] = score
		if cos < minCos {
			continue
		}
		out[NoteSessionID(id)] = score
	}
	r.expandByRelations(raw, out, lexicalCands)
	return out
}

// expandByRelations 关系通道（M4）：把声明关系的对端带进候选，只做排序。
//
// 为什么这必然是一条“发现通道”（引入新条目）而不是“加成”：一条边两端都在候选时，
// 对称加成不改相对顺序；对端不在候选时无处可加 —— 所以关系唯一能做的是“把词面上进不来
// 的那条带进来”。而发现通道在本项目的纪律是**受到极强约束**的：
//
//  1. **只在词法饿着时开**（与 onehop 同一道门）：词法充足时（路径/命令/报错原文类查询）
//     关系信息本来就冗余，多一条候选只可能仿 precision；
//  2. **分数 = 源分 × W**（默认 0.3）且**不得超过当前最高分的 CAP**（默认 0.9）：
//     目标是“紧跟在源后面”，不是“抢第一名”；
//  3. 只收 declared（人看过证据写下的）且 kind 由 MNEMO_NOTE_REL_KINDS 限定；
//  4. 默认关（W=0）—— 过门才改默认。
//
// 背景：B2 四轮证明“事后从摘要抽关系”密度上不去（换素材 0.35→0.10）；而关系问题集上
// 词面不相似的对照样里，**69% 的题里源已进候选、对端却不在前 3** —— 这就是它要干的活。
// noteRelDefaultW 关系通道的默认强度（2026-11-30 过门后从 0 改成 0.9）。
//
// 过门的实测（方案 §9.11）：固定题集 20 对 → 救回 8 对、变差 0，McNemar p=0.0078；
// 另外两次独立改写分别 5/10（p=0.0625）与 8/12（p=0.0078）——**0 变差在三次里一致**。
// 八套集全部零损伤（needles 635/642/642、en-80 40/49/53、notes-20/xling/paraphrase 不变）、
// 反例集误召不变（1/10）、延迟 +0~4 ms。
const noteRelDefaultW = 0.9

func (r *Recaller) expandByRelations(raw map[int64]float64, out map[string]float64, lexicalCands int) {
	w := envFloat("MNEMO_NOTE_REL_W", noteRelDefaultW)
	if w <= 0 || len(raw) == 0 {
		return
	}
	// "只在词法饿着时开"这套门**判据是坏的**（2026-11-30 实测）：词法候选是截断后的池大小
	// （各 200），只要任意一个词命中就是 200，于是 36 题里 32 题都"不饿"，门永远拦住。
	// 所以默认不 gate（0），改用 **cap 控风险**（对端分数不超最高分的 CAP 倍）；
	// `MNEMO_NOTE_REL_GATE=1` 保留旧行为给人对比用（阈值写死 5：原来的 MNEMO_ONEHOP_WEAK
	// 随 1-hop 一起删了，那条门本来就是坏的，不值得再留一个旋钮）。
	if envInt("MNEMO_NOTE_REL_GATE", 0) == 1 && lexicalCands >= 5 {
		return
	}
	cap := envFloat("MNEMO_NOTE_REL_CAP", 0.9)
	kinds := splitKinds(os.Getenv("MNEMO_NOTE_REL_KINDS"))

	ids := make([]int64, 0, len(raw))
	for id := range raw {
		ids = append(ids, id)
	}
	partners, err := r.db.NoteRelPartners(ids, kinds)
	if err != nil {
		return // 锦上添花通道：表有问题不该让整次召回失败
	}
	maxScore := 0.0
	for _, sc := range out {
		if sc > maxScore {
			maxScore = sc
		}
	}
	for src, list := range partners {
		srcScore, ok := raw[src]
		if !ok {
			continue
		}
		for _, p := range list {
			key := NoteSessionID(p.NoteID)
			if _, exists := out[key]; exists {
				continue // 已经在结果里：不改它的名次（那会变成双向加成，等于白做）
			}
			// 注意：**不能**因为"它在 raw 里就算词法看见了"就跳过 —— raw 是不做 minCos
			// 过滤的候选集，而 out 才是活下来的结果。对端常常在 raw 里但没过 minCos
			// （词面不够像），那种情况正是关系通道该拉回来的（2026-11-30 实测：
			// 加上这条判断后 34/36 题不变，去掉后才有改善）。
			sc := srcScore * w
			if limit := maxScore * cap; sc > limit {
				sc = limit
			}
			out[key] = sc
		}
	}
}

// splitKinds 解析 `MNEMO_NOTE_REL_KINDS`（逗号分隔）；空 → 默认两类。
func splitKinds(s string) []string {
	var out []string
	for _, k := range strings.Split(s, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// hasNoteProject 库里有没有这个项目的笔记（决定"项目偏向"要不要生效）。
// 只有 accepted 的笔记算数：全被取代的项目名与猜错的名字一样没有意义。
func (r *Recaller) hasNoteProject(ctx context.Context, project string) bool {
	var one int
	// 拼写不敏感（`fooproj` / `foo-proj` / `foo_proj` 是同一个项目）：SQL 侧用同一个键，
	// 免得 Go 侧与 SQL 侧给出两种判断。
	err := r.db.R().QueryRowContext(ctx,
		`SELECT 1 FROM notes WHERE state IN ('accepted','provisional')
		   AND REPLACE(REPLACE(lower(project),'-',''),'_','') = ?1 LIMIT 1`, proj.KeySpelling(project)).Scan(&one)
	return err == nil && one == 1
}

// noteCandidates 两路 FTS 取候选（各 LIMIT 200，两路都用 OR：候选阶段只求"沾边"，
// 精确性交给后面的覆盖率）。
func (r *Recaller) noteCandidates(ctx context.Context, norm string) ([]int64, error) {
	const eligible = `n.state IN ('accepted','provisional') AND n.superseded_by IS NULL`
	var lanes []struct {
		sql string
		arg string
	}
	if a := wordQueryJoin(norm, true); a != "" {
		lanes = append(lanes, struct{ sql, arg string }{`SELECT n.id FROM notes_fts f
			JOIN notes n ON n.id = f.rowid
			WHERE f.notes_fts MATCH ?1 AND ` + eligible + ` ORDER BY f.rank LIMIT 200`, a})
	}
	if a := bigramOR(norm); a != "" {
		lanes = append(lanes, struct{ sql, arg string }{`SELECT n.id FROM notes_cjk f
			JOIN notes n ON n.id = f.rowid
			WHERE f.notes_cjk MATCH ?1 AND ` + eligible + ` ORDER BY f.rank LIMIT 200`, a})
	}
	seen := map[int64]struct{}{}
	var ids []int64
	for _, ln := range lanes {
		rows, err := r.db.R().QueryContext(ctx, ln.sql, ln.arg)
		if err != nil {
			continue // 表不存在（v9 之前的老库）就当没这一路
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		rows.Close()
	}
	// 候选上限：两条路各 200，最多 400 条；笔记一般只有几百条，够用且不会失控
	if len(ids) > 400 {
		ids = ids[:400]
	}
	return ids, nil
}

// hasIdentToken 查询里有没有"像路径/标识符/命令"的 token（笔记对这类查询没有价值）。
//
// 判据故意宽松而简单：带 / . _ : - 且长度 ≥6 的 ASCII 串（`internal/store/schema.go`、
// `go build ./...`、`--mode=recall`），或者纯 ASCII 长度 ≥14 的串（哈希/长标识符）。
func hasIdentToken(norm string) bool {
	for _, f := range strings.Fields(norm) {
		if len(f) < 6 {
			continue
		}
		ascii := true
		for _, r := range f {
			if r > 127 {
				ascii = false
				break
			}
		}
		if !ascii {
			continue
		}
		if strings.ContainsAny(f, "/._:-") || len(f) >= 14 {
			return true
		}
	}
	return false
}

// queryTokens 查询的 bigram token 集合（去重、按 unicode61 再切一遍）。
func queryTokens(norm string) []string {
	return ftsTokens(strings.Join(strings.Fields(store.Bigrams(norm)), " "))
}

// ftsTokens 把 bigram 串按 unicode61 的切分方式再切一遍。
//
// 必须切：store.Bigrams 把 `tools/sandbox.sh` 当一个 token 保留，
// 但 FTS5 的 unicode61 会在 `/` `-` `.` 上切开（local sandbox run sh）。
// 覆盖率的 Go 侧比较如果不跟着切，就会出现"FTS 命中了、覆盖率却算 0"
// （实测：`sandbox` 查不到 `tools/sandbox.sh` 所在的笔记）。
func ftsTokens(s string) []string {
	seen := map[string]struct{}{}
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		t := strings.ToLower(string(cur))
		cur = cur[:0]
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			cur = append(cur, r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// noteScore 笔记与查询的关系：覆盖率（查询的词有多少被笔记提到）+ 余弦（这条笔记有多聚焦）。
//
// 为什么不用 IDF：笔记库太小（几十条），df 就是噪声 —— 「存在」只在 1 条笔记里出现过就被
// 判成稀有词，于是随机串 `zzq…不存在的词` 的覆盖率反比真实提问还高（实测 0.58 vs 0.38）。
// IDF 要么建在事件语料上（十几万条，才是真信号），要么就别用；这一版是后者 ——
// 随机串的噪声交给"像人话"那道门（synthEligible，合成问 / LSA / 向量三条路用的是同一道）。
func noteScore(qTokens, nTokens []string) (cov, cos float64) {
	if len(qTokens) == 0 || len(nTokens) == 0 {
		return 0, 0
	}
	have := make(map[string]struct{}, len(nTokens))
	for _, t := range nTokens {
		have[t] = struct{}{}
	}
	hit := 0
	for _, t := range qTokens {
		if _, ok := have[t]; ok {
			hit++
		}
	}
	if hit == 0 {
		return 0, 0
	}
	return float64(hit) / float64(len(qTokens)),
		float64(hit) / math.Sqrt(float64(len(qTokens))*float64(len(have)))
}

// hydrateNotes 把笔记伪会话补成 Hit（笔记没有 events 行，hydrate 查不到会话就得落空）。
// 标题取笔记首句（截断），来源给 project —— 与真实会话的渲染形态保持一致。
func (r *Recaller) hydrateNotes(ctx context.Context, ids []int64, snippet int) (map[string]Hit, error) {
	out := map[string]Hit{}
	if len(ids) == 0 {
		return out, nil
	}
	notes, err := r.db.NotesByIDs(ids)
	if err != nil {
		return nil, err
	}
	// 声明为“结论相反”的对端（v15）：默认开，`MNEMO_NOTE_CONFLICT=0` 关。
	//
	// 为什么默认开而不是像 onehop 那样默认关：这条不改排序、不新增候选，只在一行命中后面
	// 加一句“另一条结论跟它相反” —— 它防的是正确性问题（两条矛盾结论一起进注入，
	// 模型会拿其中一条当依据继续推），不是“涨不涨 hit@k”。而且只收 declared 边：
	// 模型判的矛盾不进注入（库里已经有一对是误判）。
	var conflicts map[int64][]store.NoteConflict
	if envInt("MNEMO_NOTE_CONFLICT", 1) != 0 {
		if cs, err := r.db.NoteConflicts(ids, 80); err == nil {
			conflicts = cs
		}
	}
	for id, n := range notes {
		text := n.Text
		if snippet > 0 && len(text) > snippet {
			text = trimBrokenTail(text[:snippet])
		}
		h := Hit{
			SessionID:     NoteSessionID(id),
			Project:       n.Project,
			Title:         noteTitle(n.Text),
			StartedAt:     n.CreatedAt,
			Provisional:   n.State == "provisional",
			Event:         EventHit{Kind: "note", Text: text},
			SourceSession: n.SourceSession,
		}
		for _, c := range conflicts[id] {
			h.Conflicts = append(h.Conflicts, ConflictRef{NoteID: c.NoteID, Text: c.Text, Evidence: c.Evidence})
		}
		out[NoteSessionID(id)] = h
	}
	return out, nil
}

// noteTitle 笔记首句（没有句号就用整段，交给调用方按字符截断）。
func noteTitle(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if i := strings.IndexAny(text, "。！？!?\n"); i > 0 {
		return text[:i]
	}
	return text
}

// isOrphanNote 这条笔记的来源会话是不是已经不在（删了/从没索引成功）。
//
// 懒加载一次（默认 0.5 = 要降权，所以第一次真的退到 orphan 判定时才查库；一个进程只查一次）。
// 与 `store.AuditNotes` 的 orphan 判据同一个口径：会话不存在或 `deleted_at` 非空。
func (r *Recaller) isOrphanNote(id int64) bool {
	r.orphanOnce.Do(func() {
		r.orphan = map[int64]bool{}
		// 与 `store.AuditNotes` 的 orphan 判据保持**完全一致**，否则"verify 说有来源、
		// 召回侧却当它没来源"：两条口径一旦分叉，降权开关就成了随机行为。
		//
		// 两个细节都是真踩过的：
		//   · 会话 id 可能是八位短写（`--session 01a0004f`）→ 精确匹配会造出一批假 orphan；
		//   · 跨机同步来的结论（source_foreign=1）来源在**别的机器**上，那是设计使然，不算 orphan。
		rows, err := r.db.R().Query(`SELECT n.id FROM notes n
			WHERE n.source_session IS NOT NULL AND n.source_session <> ''
			  AND COALESCE(n.source_foreign,0) = 0
			  AND NOT EXISTS (
			    SELECT 1 FROM sessions s
			    WHERE s.deleted_at IS NULL
			      AND (s.id = n.source_session OR s.id LIKE n.source_session || '%'))`)
		if err != nil {
			return // 查不了就当没有：降权是增强，不该让召回失败
		}
		defer rows.Close()
		for rows.Next() {
			var nid int64
			if err := rows.Scan(&nid); err == nil {
				r.orphan[nid] = true
			}
		}
	})
	return r.orphan[id]
}

// decayAnchorMS 时间衰减的年龄锚点（P2，`MNEMO_DECAY_ANCHOR`）。
//
// 默认 updated_at（与历史口径一致：改写/复核会刷新它）；
// verified_at 模式优先用上次核验通过的时间，**未核验（0）回退 updated_at** ——
// 这样"没核验过"的结论不会被当成"很久以前核验过"而误淘汰。
func decayAnchorMS(n store.Note, mode string) int64 {
	if mode == "verified_at" && n.VerifiedAt > 0 {
		return n.VerifiedAt
	}
	return n.UpdatedAt
}
