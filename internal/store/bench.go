package store

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/tier"
)

// BenchResult 一次评测的落库结果（每套集一行）。
//
// 为什么落库而不是只写文档：文档里的成绩会慢慢和机器现状脱钩 ——
// 库重建过、通道删过、权重改过，而文档还留着旧数字。"体检时能对上"比"文档写得好"重要。
type BenchResult struct {
	Set   string  `json:"set"`
	Kind  string  `json:"kind"` // 分类（needles/paraphrase/... 或 合计）
	N     int     `json:"n"`
	Hit1  int     `json:"hit1"`
	Hit3  int     `json:"hit3"`
	Hit8  int     `json:"hit8"`
	MRR   float64 `json:"mrr"`
	FP    int     `json:"fp"`
	P50MS int     `json:"p50_ms"`
	P95MS int     `json:"p95_ms"`
	// R8 多证据覆盖率（v16）；R8Set=false 表示这套集没有多真值条目 ——
	// 落库写成 NULL，而不是 0（0.00 会被当成"一条证据也没读到"）。
	R8    float64 `json:"r8"`
	R8Set bool    `json:"r8_set"`
	// Project 这次评测用的笔记偏置口径（v17）：线上是 cwd 的目录名，旧 bench 是空串。
	// 空串与"老的、没记过的行"不可区分 —— 显示时只在非空时打出来。
	Project string `json:"project,omitempty"`
	// v20 成绩归因四列：空串 = v20 之前的旧行（不可归因、不作地板）。
	// 为什么必须有它们（2026-12-06 复核）：成绩不可归因时，"库里的数是旧版本跑的"
	// 这件事只能靠人去记；而文档、库内、真机三套数就是这么分叉的。
	Version  string `json:"mnemo_version,omitempty"` // 跑评测的二进制版本（git describe / release tag）
	Commit   string `json:"build_commit,omitempty"`  // 该二进制的构建 commit
	BinPath  string `json:"bin_path,omitempty"`      // 实际被评测的那个二进制路径
	Snapshot string `json:"db_snapshot,omitempty"`   // 跑评测用的库（快照路径；活库也记，但 doctor 另有口径）
	// v23 重排口径（纪律③）：off / on-local / on-remote；空串 = v23 之前的旧行（不可归因）。
	// Degraded 本次降级的查询条数（服务忙时重排整批超时→静默放行原顺序），>0 时这组数不可信。
	// RerankRaw 读路径归一后的**原值**（仅当盘上值与档位矛盾时非空，如 base 行写着 on-local）：
	// 归一不留痕就等于改了历史数字的口径，日后核对无从判断是哪边错。
	// RerankDegradedRaw 同时保留原来的降级条数（归一成 off 时 Degraded 会被清零）。
	Rerank            string `json:"rerank_state,omitempty"`
	RerankDegraded    int    `json:"rerank_degraded,omitempty"`
	RerankRaw         string `json:"rerank_state_raw,omitempty"`
	RerankDegradedRaw int    `json:"rerank_degraded_raw,omitempty"`
	Tier              string `json:"tier"`
	Mode              string `json:"mode,omitempty"`
	// EmbedModel 这次评测用的 embedding 模型口径（v25）：与 db_snapshot 一起构成代次键（见 Generation）。
	// 空串 = v25 之前的旧行、base 档（不调模型）或当时没配 embed_model（不可归因）。
	EmbedModel string `json:"embed_model,omitempty"`
	SessionsAt int    `json:"sessions_at"` // 跑这次评测时库里有几个会话（用来判断"成绩是否过期"）
	CreatedAt  int64  `json:"created_at"`
}

// SaveBenchResults 覆盖式写入"某套集 + 档位"的最新结果（同一 set 只留最近一次）。
//
// 只留最新：这些数字的用途是"体检时和现状对照"，不是历史档案 ——
// 历史另存一行到 $MNEMO_HOME/trend/bench.jsonl（`AppendBenchTrend`，每次 --save 追加）。
// 留全量会让 doctor 读得越来越慢，而那点历史只有趋势页要。
// BenchProvenance 这次评测的"谁跑的、跑在哪"（v20 起随每行落库）。
//
// 三个都空 = 老行为；调用方应当总是填满 —— doctor 会把空版本的行标成"不可归因、不作地板"，
// 而不是把它们混进"成绩是否过期"的判定。
type BenchProvenance struct {
	Version  string
	Commit   string
	BinPath  string
	Snapshot string
	// v23：重排通道口径（off / on-local / on-remote + 本次降级次数）。
	Rerank         string
	RerankDegraded int
}

// Carried 这一行是不是从快照**搬运**来的（而不是新测量）。
//
// 当前判定就是「带 created_at」：`bench baseline --promote` 搬快照行时保留原时间戳（见 SaveBenchResults），
// 现场跑出来的测量行不带。它同时是「不能拿当前配置去补口径」的信号：搬运行的口径只能照抄快照。
func (r BenchResult) Carried() bool { return r.CreatedAt > 0 }

// Generation 一条成绩行的代次键（db_snapshot + embed_model）：两者任一不同就是不同代次
// （换了库/换了 embedding 模型，分数不在同一口径），不能跨代比，只能提示。
func (r BenchResult) Generation() string {
	return r.Snapshot + "\x00" + r.EmbedModel
}

// SameGeneration 两条成绩行是否同一代次（同快照 + 同 embedding 模型）。
func SameGeneration(a, b BenchResult) bool { return a.Generation() == b.Generation() }

// benchResolveEmbedModel 与 vector.ResolveConfig(db).Model（retrieve.ResolveEmbed 同源）同口径：
// 环境变量 MNEMO_EMBED_MODEL > 库内 meta embed_model > 空。
// 为什么在 store 里重写而不 import internal/vector：vector 已 import store，反向引用成环。
func benchResolveEmbedModel(d *DB) string {
	if v := strings.TrimSpace(os.Getenv("MNEMO_EMBED_MODEL")); v != "" {
		return v
	}
	if v, err := d.MetaGet("embed_model"); err == nil {
		return strings.TrimSpace(v)
	}
	return ""
}

// ensureBenchEmbedModelColumn 幂等补 bench_results.embed_model 列。
//
// 本来该落在 schema.sql + ensureColumns（schema.go 顶部约定）；写路径补列后
// LatestBenchResults 的缺列回落（benchResultColumns）保证旧快照照常能读。
func (d *DB) ensureBenchEmbedModelColumn() error {
	rows, err := d.w.Query(`PRAGMA table_info(bench_results)`)
	if err != nil {
		return err
	}
	has := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt any
		if rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk) == nil && name == "embed_model" {
			has = true
		}
	}
	rows.Close()
	if has {
		return nil
	}
	_, err = d.w.Exec(`ALTER TABLE bench_results ADD COLUMN embed_model TEXT NOT NULL DEFAULT ''`)
	return err
}

func (d *DB) SaveBenchResults(set, tierName, mode string, rows []BenchResult, sessionsAt int, p BenchProvenance) error {
	// 写路径**不改写**调用方给的 provenance：盘上就该是「当时测到什么」。
	// base 档恒 off 这条不变量放在读路径归一（LatestBenchResults 同时留 RerankRaw），
	// 否则备份库/文档/工具输出三方不一致时没人说得清是谁改的（2026-12-08 审查）。
	if err := d.ensureBenchEmbedModelColumn(); err != nil {
		return err
	}
	// embed_model 口径只在「这一档真会调 embedding」且「行是新测量」时才回落当前配置：
	//   - base 档不调模型 → 写出来的行根本没调过 embedding，盖上一个模型名就是伪造归因；
	//   - 搬运（Carried，promote 从快照搬的行）→ 空串是快照里的实情（当时没配/旧版本），
	//     盖成今天的配置同样是把「不可归因」的状态抹掉。
	// 行自带非空一律原样保留（promote 搬行时就是靠它把快照口径带过来）。
	rowTier, terr := tier.Parse(tierName)
	usesEmbed := terr == nil && tier.Allows(rowTier, "vector-embed")
	resolvedEmbed := ""
	if usesEmbed {
		resolvedEmbed = benchResolveEmbedModel(d)
	}
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 覆盖式写入：同一套集 + 档位 + mode 只留最近一次。
	//
	// 按 **basename** 清，而不是按完整路径：历史上有相对路径写进来的行
	// （早期跑 `bench eval --set bench/golden/x.jsonl`），也有绝对路径的行 ——
	// 混着存会让同一套集在 `doctor` / 趋势页里变成两行（同名、互为“旧成绩”）。
	base := filepath.Base(set)
	{
		rows, qerr := tx.Query(`SELECT DISTINCT set_path FROM bench_results WHERE tier = ? AND COALESCE(mode,'') = ?`, tierName, mode)
		if qerr == nil {
			var stale []string
			for rows.Next() {
				var p string
				if rows.Scan(&p) == nil && filepath.Base(p) == base {
					stale = append(stale, p)
				}
			}
			rows.Close()
			for _, p := range stale {
				if _, err := tx.Exec(`DELETE FROM bench_results WHERE set_path = ? AND tier = ? AND COALESCE(mode,'') = ?`,
					p, tierName, mode); err != nil {
					return err
				}
			}
		}
	}
	now := time.Now().UnixMilli()
	for _, r := range rows {
		var r8 any // 单真值集写 NULL
		if r.R8Set {
			r8 = r.R8
		}
		// 带 created_at 的行（`bench baseline --promote` 从快照搬过来的）保留原时间戳：
		// 一律写成 now 会让上周的成绩看起来刚跑过，evalDue/doctor 的过期判定因此永远不触发。
		createdAt := now
		if r.Carried() {
			createdAt = r.CreatedAt
		}
		// embed_model 按行优先（promote 搬运保留快照里的口径）：空值只在「新测量 + 该档会调模型」时
		// 回落当前配置；搬运行的空值保持空（不可归因），base 档行也写空串。
		embedModel := r.EmbedModel
		if embedModel == "" && !r.Carried() && usesEmbed {
			embedModel = resolvedEmbed
		}
		if _, err := tx.Exec(`INSERT INTO bench_results
			(set_path, kind, n, hit1, hit3, hit8, mrr, fp, p50_ms, p95_ms, tier, mode, sessions_at, created_at,
			 r8, project, mnemo_version, build_commit, bin_path, db_snapshot, rerank_state, rerank_degraded, embed_model)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			set, r.Kind, r.N, r.Hit1, r.Hit3, r.Hit8, r.MRR, r.FP, r.P50MS, r.P95MS, tierName, mode, sessionsAt, createdAt,
			r8, r.Project, p.Version, p.Commit, p.BinPath, p.Snapshot, p.Rerank, p.RerankDegraded, embedModel); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BenchTrend 一条历史趋势记录（每次 `bench eval --save` 追加一行）。
//
// 为什么单独一个文件而不是查 bench_results：那张表只留最新一次（doctor 要读得快），
// 而"这一路是怎么走的"需要历史。文件是追加写、坏了就跳过的弱结构 —— 它是给界面画火花线用的，
// 不是账本。
type BenchTrend struct {
	At       string  `json:"at"`   // 本地时间 "2006-01-02T15:04"
	Set      string  `json:"set"`  // basename
	Tier     string  `json:"tier"` // base / pro
	Mode     string  `json:"mode,omitempty"`
	Score    string  `json:"score"` // "hit1/hit3/hit8" 三元组
	N        int     `json:"n"`
	MRR      float64 `json:"mrr"`
	R8       float64 `json:"r8,omitempty"`      // v16：多证据覆盖率（单真值集缺省）
	R8Set    bool    `json:"r8_set,omitempty"`  // 没有多真值条目时不写这个字段
	Project  string  `json:"project,omitempty"` // v17：这次跑的 project 口径
	Sessions int     `json:"sessions"`
	// v20：版本 + 快照。有了它们，"这条火花线是不是同一批代码跑出来的"才有答案。
	Version  string `json:"version,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	// v23：重排口径（off / on-local / on-remote）与本次降级次数。
	Rerank         string `json:"rerank_state,omitempty"`
	RerankDegraded int    `json:"rerank_degraded,omitempty"`
}

// AppendBenchTrend 往 $MNEMO_HOME/trend/bench.jsonl 追加一行（O_APPEND，崩溃最多留半行）。
func AppendBenchTrend(home string, t BenchTrend) error {
	if home == "" {
		return nil
	}
	dir := filepath.Join(home, "trend")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "bench.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// LatestBenchResults 每套集的最新一行（按 set 聚合，含"合计"行）。
//
// 读路径必须能吃比代码旧的库：`bench baseline --promote` 的源是**快照**，而 OpenRead
// 不跑 ensureSchema —— 硬 SELECT 后加的列会让"旧快照整份读不了"（2026-12-08 实测：v22 快照
// 报 `no such column: rerank_state`）。缺列就用默认值（空串/NULL/0），与"那列还没记过"同义。
func (d *DB) LatestBenchResults() ([]BenchResult, error) {
	have := d.benchResultColumns()
	col := func(name, fallback string) string {
		if have[name] {
			return name
		}
		return fallback
	}
	rows, err := d.r[0].Query(`SELECT set_path, kind, n, hit1, hit3, hit8, mrr, fp, p50_ms, p95_ms,
		tier, COALESCE(mode,''), sessions_at, created_at, ` + col("r8", "NULL") + `, ` +
		col("project", "''") + `, ` + col("mnemo_version", "''") + `, ` + col("build_commit", "''") +
		`, ` + col("bin_path", "''") + `, ` + col("db_snapshot", "''") + `, ` +
		col("rerank_state", "''") + `, ` + col("rerank_degraded", "0") + `, ` +
		col("embed_model", "''") + `
		FROM bench_results ORDER BY set_path, tier, kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BenchResult
	for rows.Next() {
		var r BenchResult
		var r8 sql.NullFloat64
		if err := rows.Scan(&r.Set, &r.Kind, &r.N, &r.Hit1, &r.Hit3, &r.Hit8, &r.MRR, &r.FP,
			&r.P50MS, &r.P95MS, &r.Tier, &r.Mode, &r.SessionsAt, &r.CreatedAt, &r8, &r.Project,
			&r.Version, &r.Commit, &r.BinPath, &r.Snapshot, &r.Rerank, &r.RerankDegraded, &r.EmbedModel); err != nil {
			return nil, err
		}
		if r8.Valid {
			r.R8, r.R8Set = r8.Float64, true
		}
		// base 档零模型：重排恒 off。盘上若存着 on-local/on-remote（a7b3ee4 只看环境变量
		// 写进去的，或从另一端的旧库搬来的），读路径按档位归一 —— 这是可复用的修正路径：
		// 不必改迁移、不必逐库 UPDATE，任何读都能得到同一口径。空串仍表示没记过，不伪造历史。
		// 但**归一必须留痕**：原值进 RerankRaw（--json 可见），列表/doctor 记一行“按档位归一了
		// N 行”；否则备份库与文档表头对不上时，没人能回答“谁改的”（2026-12-08 审查）。
		// 只看**行里记的档位**（Parse），不看当前 env/能力开关 —— 那会拿今天的设置改历史数字的读法。
		if tt, err := tier.Parse(r.Tier); err == nil && !tier.IsPro(tt) && r.Rerank != "" && r.Rerank != "off" {
			r.RerankRaw, r.RerankDegradedRaw = r.Rerank, r.RerankDegraded
			r.Rerank, r.RerankDegraded = "off", 0
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// benchResultColumns bench_results 实际有哪些列（旧快照少列时不报错）。
// 表不存在就返回空集：调用方的 SELECT 同样会报错，但错误来自真正的查询而不是这里。
func (d *DB) benchResultColumns() map[string]bool {
	out := map[string]bool{}
	rows, err := d.r[0].Query(`PRAGMA table_info(bench_results)`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt any
		if rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk) == nil {
			out[name] = true
		}
	}
	return out
}

// BenchResultAge 某套集最近一次评测距今多久（毫秒）；没跑过返回 -1。
//
// 为什么按 set 单独问：`mnemo bench schedule --set X` 只关心 X 该不该重跑，
// 而 LatestBenchResults 是"全部套集"的视图（doctor 用）。
func (d *DB) BenchResultAge(set string) (int64, error) {
	var at int64
	err := d.r[0].QueryRow(`SELECT COALESCE(MAX(created_at),0) FROM bench_results WHERE set_path = ?1`, set).Scan(&at)
	if err != nil {
		return -1, err
	}
	if at == 0 {
		return -1, nil
	}
	return NowMS() - at, nil
}
