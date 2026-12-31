package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/adapters/sources"
	"github.com/nekoleamo/mnemo/internal/detect"
	"github.com/nekoleamo/mnemo/internal/maint"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/redact"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// defaultDBSize 默认库路径：~/.mnemo/mnemo.db（开发期用 --db 指到工作树）。
// defaultDB 默认库路径：--db > --root > $MNEMO_DB > $MNEMO_HOME/mnemo.db（默认 ~/.mnemo/mnemo.db）。
//
// 为什么认 $MNEMO_DB（2026-11-26）：库不一定要在 ~/.mnemo —— 真实语料常放在项目目录里
// （`$MNEMO_DB=~/Documents/Working/<项目>/mnemo.db`），MCP 配置与扩展都指向那里，只有 CLI 不认
// 这个环境变量。后果是**两个库都在长**：`mnemo status`（不带 --db）看到的是空库，
// `mnemo setup` 重写 MCP 配置会把 harness 指到空库，而召回“看着能用”只是少了全部语料。
// 优先级里 $MNEMO_DB 排 --root 后面：显式 --root 是“这次换个数据目录”，比长期配置更具体。
//
// 这里以前只在 status.go 里写，而 index/recall/blob 三个命令的 --db 默认值是相对路径
// "mnemo.db" —— 在任意目录跑 index 就会建一个 ./mnemo.db 并索引进去，而 recall/inject
// 读的是 ~/.mnemo/mnemo.db，结果永远是空命中且不报错。默认值现在只有这一处。
func defaultDB() string {
	if v := strings.TrimSpace(os.Getenv("MNEMO_DB")); v != "" {
		return v
	}
	return filepath.Join(dataRoot(), "mnemo.db")
}

// defaultPiRoot pi 会话根目录（探测表为准，环境变量 MNEMO_PI_ROOT 可覆盖）。
func defaultPiRoot() string { return detectRoot("pi") }

// defaultClaudeRoot Claude Code 的会话根目录。
func defaultClaudeRoot() string { return detectRoot("claude") }

// defaultCodexRoot Codex CLI 的 rollout 根目录。
func defaultCodexRoot() string { return detectRoot("codex") }

// detectRoot 取探测表里某个 harness 的根目录（未知 id 返回空串）。
func detectRoot(id string) string {
	for _, h := range detect.Known() {
		if h.ID == id {
			return h.Root
		}
	}
	return ""
}

// applyEmbedFlags 把 --embed-url / --embed-model / --embed-key-env 写进 meta（空值不写）。
//
// 为什么要抽出来（2026-11-28 修）：init 与 setup 各写一遍就会出现"一处支持、一处 unknown flag" 的分裂
// —— setup 的 Long 示例里写着 --embed-url，实则那个 flag 只在 init 上，用户照抄直接报错。
func applyEmbedFlags(db *store.DB, embedURL, embedModel, embedKeyEnv string) error {
	for _, kv := range []struct{ key, val string }{
		{"embed_url", embedURL}, {"embed_model", embedModel}, {"embed_key_env", embedKeyEnv},
	} {
		if kv.val == "" {
			continue
		}
		if _, err := db.W().Exec(`INSERT INTO meta(key, value) VALUES(?1, ?2)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, kv.key, kv.val); err != nil {
			return err
		}
	}
	return nil
}

func initCmd() *cobra.Command {
	var dbPath, piRoot, claudeRoot, codexRoot, tier, embedURL, embedModel, embedKeyEnv string
	c := &cobra.Command{
		Use:   "init",
		Short: "建库并登记采集源（幂等；只登记本机真实存在的目录）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			// 只登记目录存在的源：新用户往往只用过一个 harness，
			// 登记一个不存在的根目录会让 doctor 报"源停更"，反而吓人。
			for _, h := range detect.Known() {
				// 老 flag 仍然可以把源指到非默认位置；显式给空串 = 这个源不登记
				root := h.Root
				switch h.ID {
				case "pi":
					root = piRoot
				case "claude":
					root = claudeRoot
				case "codex":
					root = codexRoot
				}
				if root == "" {
					continue
				}
				if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
					fmt.Fprintf(out, "跳过 %s：目录不存在（%s）\n", h.Label, root)
					continue
				}
				if err := db.UpsertSource(store.Source{ID: h.ID, Kind: "jsonl", Root: root}); err != nil {
					return err
				}
			}
			// 库信息在档位处理之后打印（否则 --tier pro 时会先打印旧的 base）
			srcs, err := db.SourceHealthAll()
			if err != nil {
				return err
			}
			if len(srcs) == 0 {
				fmt.Fprintln(out, "采集源：无")
			}
			for _, s := range srcs {
				fmt.Fprintf(out, "采集源：%s（%s）\n", s.ID, srcs2root(db, s.ID))
			}
			// pro 档的 embedding 目标：本地（本机 llama.cpp）与线上（OpenAI 兼容）都行。
			// 存进 meta 而不是只靠环境变量：换 embedding 是"建库级"决定（向量表按模型建），
			// 忘了 export 就会用新模型查老向量，结果没意义。
			if err := applyEmbedFlags(db, embedURL, embedModel, embedKeyEnv); err != nil {
				return err
			}
			// 档位：base（默认，**召回时不调任何模型**）/ pro（允许调模型：本机或线上 embedding）
			switch tier {
			case "base", "pro":
				if _, err := db.W().Exec(`INSERT INTO meta(key, value) VALUES('tier', ?1)
					ON CONFLICT(key) DO UPDATE SET value = excluded.value`, tier); err != nil {
					return err
				}
				fmt.Fprintf(out, "档位：%s\n", tier)
			case "":
			default:
				return fmt.Errorf("--tier 只能是 base 或 pro（拿到 %q）", tier)
			}
			fmt.Fprintf(out, "库：%s（schema v%d, tier=%s）\n", db.Path(), store.SchemaVersion, tierOf(db))
			// 本机标识：跨机器同步时打在每行上，便于 import 侧统计"从哪台机器来"
			if host, herr := os.Hostname(); herr == nil {
				_ = db.SetSyncOrigin(host)
			}
			fmt.Fprint(out, tierMatrix(db))
			// 总开关（`MNEMO_CAP_<KEY>=0`）必须在这里看得见：关掉一条能力之后，
			// "为什么这条通道不出现"最容易变成一次无头排查 —— 状态页是第一个该说话的地方。
			if killed := killedCaps(); len(killed) > 0 {
				fmt.Fprintf(out, "能力总开关：%s\n", strings.Join(killed, " · "))
			}
			if capUsable(db, "vector-embed") || embedURL != "" || embedModel != "" {
				cfg := retrieve.ResolveEmbed(db)
				kind := "本地"
				if cfg.Remote() {
					kind = "线上"
				}
				key := "无（本地服务不需要）"
				if cfg.Key != "" {
					key = "已设置"
				} else if cfg.Remote() {
					key = fmt.Sprintf("**未设置**（export %s=…）", cfg.KeyEnv)
				}
				fmt.Fprintf(out, "embedding：%s %s · %s · key %s\n", kind, cfg.URL, cfg.Model, key)
			}
			// 文档层（可选）：不登记目录它就永远是空的，而 doc 的尾部参考"默认开"——
			// 空库时用户只会觉得"这功能没反应"。所以这里把两条命令直接给出来。
			if roots, err := db.DocRoots(); err == nil && len(roots) == 0 {
				fmt.Fprintln(out, "可选：文档层（把仓库里的 md/代码也挂进召回尾部）")
				fmt.Fprintln(out, "  mnemo doc roots add .      # 登记目录，之后 maintain 会顺手增量索引")
				fmt.Fprintln(out, "  mnemo doc find \"你的问题\"  # 独立入口：文档检索不占会话排名")
			}
			fmt.Fprintln(out, "下一步：mnemo index")
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&tier, "tier", "", "档位：base（默认，召回零模型）/ pro（允许调模型）")
	c.Flags().StringVar(&embedURL, "embed-url", "", "pro 档 embedding 地址（本地 http://127.0.0.1:18201 或线上 OpenAI 兼容，如 https://embed.example.com/v1）")
	c.Flags().StringVar(&embedModel, "embed-model", "", "pro 档 embedding 模型名（如 Qwen3-Embedding-0.6B / Qwen3-Embedding-4B）")
	c.Flags().StringVar(&embedKeyEnv, "embed-key-env", "", "线上服务用的 key 放在哪个环境变量（默认 MNEMO_EMBED_KEY；key 本身永不入库）")
	c.Flags().StringVar(&piRoot, "pi-root", defaultPiRoot(), "pi 会话根目录")
	c.Flags().StringVar(&claudeRoot, "claude-root", defaultClaudeRoot(), "Claude Code 会话根目录")
	c.Flags().StringVar(&codexRoot, "codex-root", defaultCodexRoot(), "Codex CLI 会话根目录")
	return c
}

func statusCmd() *cobra.Command {
	var dbPath string
	var asJSON bool
	c := &cobra.Command{
		Use:   "status",
		Short: "一眼看库与各源状态",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := os.Stat(dbPath); err != nil {
				return fmt.Errorf("找不到库 %s，先跑 mnemo init", dbPath)
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			srcs, err := db.SourceHealthAll()
			if err != nil {
				return err
			}
			counts, err := db.CountsNow()
			if err != nil {
				return err
			}
			size, mod, err := db.Stat()
			if err != nil {
				return err
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"db":       dbPath,
					"schema":   store.SchemaVersion,
					"tier":     tierOf(db),
					"size":     size,
					"mod_unix": mod,
					"counts":   counts,
					"sources":  srcs,
				})
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "库 %s  %s  schema v%d  tier=%s\n",
				dbPath, humanBytes(size), store.SchemaVersion, tierOf(db))
			fmt.Fprintf(out, "会话 %d · 事件 %d · 笔记 %d · 外置大文本 %d\n",
				counts.Sessions, counts.Events, counts.Notes, counts.Blobs)
			// 压缩摘要（kind=summary）计数：回填/适配矩阵的对账位（v26 起）。
			if counts.Summary > 0 {
				fmt.Fprintf(out, "压缩摘要（kind=summary）%d 条\n", counts.Summary)
			}
			// 总开关（MNEMO_CAP_<KEY>=0）必须在这一屏看得见：关掉一条能力之后，
			// "为什么这条通道没出现"最容易变成无头排查 —— 状态页是第一个该说话的地方。
			if killed := killedCaps(); len(killed) > 0 {
				fmt.Fprintf(out, "能力总开关：%s\n", strings.Join(killed, " · "))
			}
			if len(srcs) == 0 {
				fmt.Fprintln(out, "采集源：无（先 mnemo init）")
				return nil
			}
			fmt.Fprintln(out, "源            会话    上次成功索引        状态")
			for _, s := range srcs {
				fmt.Fprintf(out, "%-13s %6d  %-18s %s\n", s.ID, s.Sessions, agoText(s.LastOKAt), srcState(s))
			}
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

func doctorCmd() *cobra.Command {
	var dbPath string
	var staleHours int
	var derivedStaleHours int
	var derivedGap float64
	var jsonOut bool
	c := &cobra.Command{
		Use:   "doctor",
		Short: "体检：源停更、索引报错、游标失效、库状态",
		Long: `体检并给出可执行的下一步。

--json：出结构化视图（problems / ok / checks[{level,text}]），给 GUI 与脚本用。
结构化视图与终端文本来自**同一批输出行** —— 不给 JSON 另写一套判断，避免两边说法不一致。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			col := &lineCollect{}
			problems := doctorReport(col, dbPath, nil, staleHours, derivedStaleHours, derivedGap)
			col.flush(cmd.OutOrStdout(), jsonOut, problems)
			return exitCode(problems)
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().IntVar(&staleHours, "stale-hours", 24, "多久没成功索引算停更")
	c.Flags().IntVar(&derivedStaleHours, "derived-stale-hours", 168, "派生层（LSA/向量/模板问）多久没重建算过期")
	c.Flags().Float64Var(&derivedGap, "derived-gap", 0.1, "派生层覆盖落后总会话数的比例超过多少算过期")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON 输出（给 GUI / 脚本）")
	return c
}

// doctorReport 跑完全部体检项，把结论行写到 w，返回问题条数。
//
// 为什么从 RunE 里抽出来：GUI 的总览页要显示"健康摘要（ok/problems 计数）"，
// 而那必须与 `mnemo doctor` 是**同一批判断** —— 界面另写一套判断，就会出现
// "终端说没问题、界面说有问题"（方案 §一 明令禁止的反模式）。
// 输出只有一种形态：一行一条带 ⚠/✓/· 标记的文本，结构化视图由 lineCollect 分类得到。
// truncatedLoudRatio 长事件截断占比超过它才 warn（默认 30%）。
//
// 0.5% 曾经是阈值，而真库长期 14% —— 结果是这条提醒永远亮着，等于把体检变成"看一眼就关掉"。
// 30% 的含义是"像换了一批语料"，那时值得看的是索引口径，而不是又跑一遍已知负收益的补尾巴。
const truncatedLoudRatio = 0.30

func doctorReport(w io.Writer, dbPath string, reused *store.DB, staleHours, derivedStaleHours int, derivedGap float64) int {
	var problems int
	warn := func(format string, a ...any) {
		problems++
		fmt.Fprintf(w, "⚠ "+format+"\n", a...)
	}
	ok := func(format string, a ...any) { fmt.Fprintf(w, "✓ "+format+"\n", a...) }

	// reused 非 nil 时复用调用方的连接（GUI 传只读连接：体检不该顺手拿到写连接，
	// 更不该为了"看一眼"去跑迁移）；nil 时按 CLI 的老路子自己开。
	db := reused
	if db == nil {
		if _, err := os.Stat(dbPath); err != nil {
			warn("找不到库 %s（先跑 mnemo init）", dbPath)
			return problems
		}
		opened, err := store.Open(dbPath)
		if err != nil {
			warn("打不开库：%v", err)
			return problems
		}
		defer opened.Close()
		db = opened
	}

	// 0. 库路径一致性：默认库与当前目录的 ./mnemo.db 不是同一个时提醒。
	// 历史上真踩过：`mnemo index` 曾经默认写相对路径，于是在任意目录建了一个 ./mnemo.db，
	// 而 recall/inject/MCP 读的是默认库 —— 结果“索引显示成功、召回永远空”，且不报错。
	if wd, err := os.Getwd(); err == nil {
		local := filepath.Join(wd, "mnemo.db")
		if abs, aerr := filepath.Abs(dbPath); aerr == nil && abs != local {
			if st, serr := os.Stat(local); serr == nil && st.Size() > 0 && !sameFile(local, abs) {
				// sameFile 兜的是"软链到同一个库"：本机 ~/.mnemo/mnemo.db 就指向工作目录里的那个库，
				// 只比字符串路径的话每次体检都在报这条假阳性（真实的"两个库"仍然会报）。
				warn("当前目录另有一个 %s（%.0f MB）：它不在本次体检的库里（%s）。核对 `mnemo status --db %s` 后再决定删/搬",
					local, float64(st.Size())/(1<<20), dbPath, local)
			}
		}
	}

	// 0.5 幽灵库：默认库（`--db` 之外那条解析链：$MNEMO_DB → $MNEMO_HOME → ~/.mnemo）
	// 与本次体检的库不是同一个、且里面已经有语料时提醒。
	//
	// 2026-11-26 真踩过：MCP 配置与 pi 扩展指向 Working 库（572 会话），而 CLI 的默认库
	// 是 `~/.mnemo/mnemo.db`（1 会话）。两边都“正常”——不带 `--db` 的命令（包括 `mnemo
	// setup` 重写 MCP 配置时用的默认值）读写的是空库，召回看起来能用只是少了全部语料。
	// 这是“配置面有两个库”唯一能提前发现的地方（撞上之后所有数字都是错的）。
	phantomDBCheck(warn, dbPath)

	// 1. schema
	var uv int
	if err := db.R().QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil {
		warn("读 user_version 失败：%v", err)
	} else if uv > store.SchemaVersion {
		// 库比二进制新：**最常见的原因是别的（更旧的）二进制在动这个库** ——
		// 2026-11-26 真踩过：MCP 配置里指向 ~/.local/bin/mnemo（schema v14 的旧构建），
		// 它一被调用就按自己的迁移链把库从 v3 升到 v4，顺手重建 lsa_docs/lsa_meta 死表。
		// 所以提示要直接指到"查 MCP 配置里的路径"，否则下次还会被它改回去。
		warn("schema 版本 %d 比二进制期望的 %d 新 —— 先看 MCP/钩子配置指向的是哪个 mnemo 二进制（很可能是个旧构建在动这个库）→ mnemo db compact 对齐后重跑体检", uv, store.SchemaVersion)
	} else if uv < store.SchemaVersion {
		warn("schema 版本 %d 落后于二进制期望的 %d（需要迁移，但当前是 squash 后单份 schema）→ 重建库最省事", uv, store.SchemaVersion)
	} else {
		ok("schema v%d", uv)
	}

	// 2. 计数与体积
	counts, err := db.CountsNow()
	if err != nil {
		warn("计数失败：%v", err)
	}
	size, _, _ := db.Stat()
	if counts.Events == 0 {
		warn("库里 0 条事件（还没索引过？）")
	} else {
		ok("%d 事件 / %d 会话 / %s", counts.Events, counts.Sessions, humanBytes(size))
	}
	// 2.5 长事件截断：尾巴被剥离到 event_blobs，FTS 只看得到前缀。
	//
	// 这条**不是待修的问题，是已量过的取舍**（2026-12-01）：`db refill-inline` 把尾巴补进 FTS
	// 是负收益（needles hit@1 −3、multi-pages R@8 −0.02、库 +21%）。所以默认只报事实（info），
	// 不拿它当"体检不通过"—— 否则 `mnemo doctor` 永远非零退出，真正的新问题混在常驻噪声里。
	// 只有占比大到"像换了一批语料"（默认 30%）才 warn：那时该看的是索引口径还合不合适，
	// 而不是又跑一遍 refill-inline。
	if counts.Events > 0 {
		if n, err := db.TruncatedEvents(0); err == nil && n > 0 {
			ratio := float64(n) / float64(counts.Events)
			switch {
			case ratio >= truncatedLoudRatio:
				warn("%d 条事件正文卡在 2048 字节（%.0f%%）：占比已超阈值 —— 先别跑 refill-inline（实测负收益，bench-tuning §131），看是不是换了批语料、该调 `index --inline-max`", n, ratio*100)
			default:
				fmt.Fprintf(w, "· 长事件截断 %d 条（%.1f%%）：尾巴不进 FTS 是**已量过的取舍**，不是待修项（refill-inline 负收益，bench-tuning §131）\n", n, ratio*100)
			}
		}
	}
	// 2.6 体积归档候选（P7）：只报告，不动库（`mnemo archive --apply` 才写）。
	// 环境变量非法/查询失败都报出来，不静默跳过（不再用哨兵把错误吞成「没有候选」）。
	if days, keep, aerr := archiveParams(); aerr != nil {
		warn("归档候选检查失败：%v", aerr)
	} else if cands, cerr := db.ArchiveCandidates(days, keep); cerr != nil {
		warn("归档候选检查失败：%v", cerr)
	} else if len(cands) > 0 {
		var reclaim int
		for _, n := range cands {
			reclaim += len(n.Text) + 256
		}
		fmt.Fprintf(w, "· 归档候选 %d 条（过期失效结论，预留最近 %d 条）· 预计回收 %d B：`mnemo archive` 默认 dry-run 可看详情\n",
			len(cands), keep, reclaim)
	}

	// 3. 各源健康度
	srcs, err := db.SourceHealthAll()
	if err != nil {
		warn("读源健康度失败：%v", err)
	}
	if len(srcs) == 0 {
		warn("没有任何采集源")
	}
	stale := time.Duration(staleHours) * time.Hour
	now := time.Now().UnixMilli()
	for _, s := range srcs {
		if !s.Enabled {
			fmt.Fprintf(w, "· 源 %s 已停用\n", s.ID)
			continue
		}
		if s.LastOKAt == 0 {
			warn("源 %s 从未成功索引", s.ID)
		} else if age := time.Duration(now-s.LastOKAt) * time.Millisecond; age > stale {
			warn("源 %s 停更 %s（上次成功 %s）", s.ID, humanAge(age), agoText(s.LastOKAt))
		} else {
			ok("源 %s 上次成功索引 %s", s.ID, agoText(s.LastOKAt))
		}
		if s.LastError != "" {
			warn("源 %s 最近一次失败：%s（%s）", s.ID, s.LastError, agoText(s.ErrAt))
		}
		if s.Sessions == 0 {
			warn("源 %s 名下 0 个会话", s.ID)
		}
		// 游标里记的文件是否还在（被清理/搬走的会话会导致「永远追不上」）
		if missing, total := missingCursorFiles(s.CursorJSON); missing > 0 {
			warn("源 %s 游标里有 %d/%d 个文件已不存在（源被清过？）", s.ID, missing, total)
		}
	}

	// 3.4 采集覆盖（R3，2026-12-01）：**「源启用 + 有会话」不等于「该采的采到了」**。
	// 本机实测过的两种静默漏采：claude 目录里 8 个 jsonl 但库里只有 2 个会话；
	// codex 目录压根不存在却从没人提过。只报"可采集文件 ≥1 且库里为 0"这一种硬缺口
	// （部分入库交给 `mnemo src check` 细看，体检不刷长表）。
	for _, sp := range sources.All() {
		root := sp.RootDir()
		if _, err := os.Stat(root); err != nil {
			continue // 没有这个目录 = 你不用那个 harness，不是缺陷
		}
		c := countCollectable(root, sp.Suffix)
		if c.main == 0 {
			continue
		}
		var sess int64
		_ = db.R().QueryRow(`SELECT COUNT(*) FROM sessions WHERE source_id = ?1`, sp.ID).Scan(&sess)
		if sess == 0 {
			warn("%s 目录里有 %d 个会话文件但库里 0 个会话（没登记或没索引）→ `mnemo src check`", sp.ID, c.main)
		}
	}

	// 3.5 起步验收：setup 跑完之后这四项必须非零（空库/只配 MCP 的典型症状）
	setupDoneCheck(w, ok, db, counts)

	// 4. 派生层新鲜度：LSA / 向量 / 模板问都是**快照**，新会话不会自动进来。
	// 这三条不检查的后果是"召回悄悄变差而没人知道"——它们都是增强路，缺了不会报错。
	// GUI：M1 只读界面随二进制 embed，能解析/资源齐就算可用（不判定、不算问题）。
	if err := checkUI(); err != nil {
		warn("GUI 资源坏了（mnemo ui 会 500）：%v → 重建二进制", err)
	} else {
		ok("GUI：mnemo ui 可用（%s，只读）", uiDefaultAddr)
	}

	capLayerCheck(w, warn, ok, db)
	dbLayerCheck(w, warn, ok, db)
	if counts.Sessions > 0 {
		derivedGapCheck(w, warn, ok, int(counts.Sessions), derivedGap, time.Duration(derivedStaleHours)*time.Hour, db)
		// 评测成绩也当派生层看：它是"某时刻对某份语料"的快照，语料变了就不再代表现状
		benchFreshCheck(w, warn, ok, db, int(counts.Sessions), derivedGap,
			time.Duration(derivedStaleHours)*time.Hour)
		// 父子边 + 每个非内置源的库增重（"已启用"这三个字不算信息）
		checkSessionTree(w, warn, ok, db)
	}
	return problems
}

// phantomDBCheck 默认库与本次体检的库不是同一个、且默认库里已经有东西时报警。
//
// 判据用“文件存在且有字节”而不是“有多少事件”：打开那个库会跑迁移（写），
// 体检不该因为“看看另一个库”就改写别人的库。
func phantomDBCheck(warn func(string, ...any), dbPath string) {
	def, derr := filepath.Abs(defaultDB())
	if derr != nil {
		return
	}
	cur, cerr := filepath.Abs(dbPath)
	if cerr != nil || sameFile(def, cur) {
		return
	}
	st, serr := os.Stat(def)
	if serr != nil || st.Size() == 0 {
		return
	}
	warn("默认库 %s（%.0f MB）与本次体检的库 %s 不是同一个：不带 --db 的命令（含 `mnemo setup` 写的 MCP 配置）会指向它 → 统一用 $MNEMO_DB 或 --db，确认无用后归档删掉",
		def, float64(st.Size())/(1<<20), dbPath)
}

// sameFile 两个路径是否指向同一个文件（软链 / 大小写差异都算同一个）。
//
// 为什么要它：把 $HOME 下的默认库换成指向真实库的软链是**推荐做法**（不然不带 --db 的调用
// 会静默读一个空库），而按字符串比路径会把这种正确配置报成"两个库"（2026-11-27 实测）。
func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return os.SameFile(sa, sb)
}

// capLayerCheck 不依赖会话数据的层体检：embedding 层、能力层、重排通道、真机入口四件。
//
// 为什么单独拎出来：derivedGapCheck 被 `counts.Sessions > 0` 门住，而这几项只读 db、环境变量
// 与家目录路径 —— 库为空（刚 init / 只配了 MCP）时整块不跑，被 `MNEMO_CAP_<KEY>=0` 关掉的
// 能力就一条 ⚠ 都不出（能力层又因 layerReportedKill 让位）→ kill 告警静默
// （2026-12-30 审查 · class=kill-warn-dropped）。
// 入口/钩子/技能四项同样只读家目录文件，与库里有几会话无关，一起外提；家目录不可解析时
// 明说跳过（不静默：否则 cron/systemd/容器里整块体检凭空消失）。
// kill 告警口径：vector-embed 由 checkEmbedLayer、rerank-local 由 checkRerankLayer、
// 其余能力（含零模型能力）由 checkCapabilityHealth 出 ⚠，互不让位（layerReportedKill）。
func capLayerCheck(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	checkEmbedLayer(out, warn, ok, db)
	checkCapabilityHealth(out, warn, ok, db)
	checkRerankLayer(warn, ok, db)
	home, herr := os.UserHomeDir()
	if herr != nil || home == "" {
		fmt.Fprintln(out, "· 家目录不可解析（HOME 未设）：钩子/技能/入口路径体检跳过（库路径用 --db 指定）")
		return
	}
	checkEntryChain(out, warn, ok, home, db.Path())
	checkInjectHook(out, warn, ok, home, db.Path())
	if exe, err := os.Executable(); err == nil {
		checkClaudeHook(out, ok, home, db.Path(), exe)
	}
	checkSkill(out, warn, ok, home)
}

// dbLayerCheck 不依赖会话数据、只看库结构与元数据的体检项。
//
// 为什么从 derivedGapCheck 里搬出来（2026-12-30 审查 · class=kill-warn-dropped 同根因）：
// 这些检查只读 schema / meta / 笔记 / 页 / 文档表，库里有 0 个会话（刚 init、只配了 MCP、
// 或者 `session_vectors` 真丢了）时同样必须报 —— 以前它们被 `counts.Sessions > 0` 门住，
// 空库上连「库缺 schema.sql 声明的对象」都不出（实测 DROP TABLE session_vectors 后 doctor
// 一声不吭，只能等召回悄悄变差）。
func dbLayerCheck(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	checkNotesHealth(out, warn, ok, db)
	checkPagesHealth(out, warn, ok, db)
	checkFactsHealth(out, warn, ok, db)
	checkMemoryHealth(out, warn, ok, db)
	checkDeepCacheHealth(out, ok, db)
	checkDocLayer(out, warn, ok, db)
	checkProjectNormalized(out, warn, ok, db)
	checkRedactHealth(out, warn, ok, db)
	checkDeadTables(out, warn, ok, db)
	checkSchemaDrift(out, warn, db)
	checkBinaryMismatch(out, warn, db)
	// 快照卫生：临时目录里躺着的评测快照（>7 天就该清，因为"库里有成绩"可能是假象）
	checkEvalSnapshots(out, warn, ok)
	// 文档里的基线表必须与库逐格一致（它是"数字口径唯一出处"，漂了就是第二套数）
	checkBaselineDoc(out, warn, ok, db)
	// 代次提示（db_snapshot + embed_model）：不同代次不跨代比，只提示，不算问题
	benchGenerationCheck(out, db)
	// 周回归的"上次成功时间"（trend/weekly.jsonl）：没有它，停摆只能靠人发现
	checkWeeklyRun(out, warn, ok)
	// 域包 ↔ 评测集成对（§5.8 第一条失败模式：换域后没人量）
	domainFreshCheck(out, warn, ok, db)
	// 注入质量趋势：每轮都付的成本，改好改坏靠这两条命中率才能看见
	injectFreshCheck(out, warn, ok, db)
	// 磁盘：DELETE 不会缩文件，长期用得知道什么时候该 vacuum
	dbSizeCheck(out, warn, ok, db)
	// checkEntryChain / checkInjectHook / checkClaudeHook / checkSkill 只用家目录路径 +
	// 环境变量，不依赖会话数据，由 capLayerCheck 在外层无条件调用（空库也跑）。
	fmt.Fprintf(out, "· %s\n", maint.Status(db, time.Now()))
}

// derivedGapCheck 检查三个派生层的覆盖率与新鲜度。
// 只在"这一层本来就在用"时检查（0 行 = 没启用，不当问题报）。
func derivedGapCheck(out io.Writer, warn func(string, ...any), ok func(string, ...any),
	total int, gap float64, stale time.Duration, db *store.DB) {
	now := time.Now().UnixMilli()

	check := func(name, rebuild string, covered int, builtAt int64) {
		if covered == 0 {
			fmt.Fprintf(out, "· %s 未启用（要的话：%s）\n", name, rebuild)
			return
		}
		missing := total - covered
		ratio := float64(missing) / float64(total)
		switch {
		case missing > 0 && ratio > gap:
			warn("%s 落后：覆盖 %d/%d 个会话（缺 %d，%.0f%%），新会话拿不到这条路 → %s", name, covered, total, missing, ratio*100, rebuild)
		case builtAt > 0 && time.Duration(now-builtAt)*time.Millisecond > stale:
			warn("%s 过期：上次构建 %s（超过 %s）→ %s", name, agoText(builtAt), humanAge(stale), rebuild)
		default:
			ok("%s 覆盖 %d/%d 个会话（%s构建）", name, covered, total, agoText(builtAt))
		}
	}

	// 覆盖要按**会话**数算（一个会话有多段向量），不然 477 会话 1258 段会显示成 "1258/477"
	//
	// 错误必须报出来（2026-11-26 的事故）：`session_vectors` 整张表在真库里不存在，
	// 这里 `err == nil` 的写法把 err 吞了 → doctor 报 0 问题，而 pro 档英文召回
	// 已经比 base 还差（en-80 43/51/54 → 7/14/20）。
	if with, _, err := db.VectorCoverage(); err != nil {
		warn("会话向量读不了（%v）→ mnemo db repair（清一下缺的对象），然后 mnemo vector build", err)
	} else {
		builtAt, _ := db.VectorBuiltAt()
		// 会话向量是 pro 档能力（vector-embed）：base 档不调模型，这一层根本不参与召回。
		// base 档若还报「落后/过期 → mnemo vector build」，会与同一份输出里 checkEmbedLayer 的
		// 「base 档不调模型，所以这条路没开」自相矛盾，还把 doctor 退出码抬成非零（2026-12-29 审查）。
		if !tier.Usable(db, "vector-embed") {
			// 先看是不是被总开关关掉：那种情况切 pro 也不生效，归因成 base 档会让用户照做一场空。
			// 这一条由 checkEmbedLayer 统一报 ⚠（计入 problems）；这里不再重复打中性 · 行 ——
			// 只打中性行会让被杀能力从 problems 里静默消失（2026-12-30 审查 · class=kill-warn-dropped）。
			switch {
			case tier.KillReason("vector-embed") != "":
			case with == 0:
				fmt.Fprintln(out, "· 会话向量 未启用（base 档不调模型；要的话先切 pro：mnemo init --tier pro）")
			default:
				fmt.Fprintf(out, "· 会话向量 覆盖 %d/%d 个会话（base 档不调模型，这条路没开）\n", with, total)
			}
		} else {
			check("会话向量", "mnemo vector build（需 embedding 服务）", with, builtAt)
			if with == 0 {
				warn("tier=pro 但库里没有会话向量：英文/复述类召回会退到比 base 更差（pro 档按设计关掉了关键词路）→ mnemo vector build")
			}
		}
		// 换模型/迁移/预算三条都是「静默降级」型缺陷：不影响退出码以外的一切，只能靠体检提前抓。
		vectorLayerCheck(warn, ok, db)
	}
	if n, builtAt, err := db.TemplateCoverage(); err == nil {
		check("规则合成问", "mnemo synth rules", n, builtAt)
	}
	// 会话卡：建成之后召回会用它（MNEMO_PRIOR_CARD），所以缺卡 = 这条路对老会话静默失效。
	if with, total, err := db.CardCoverage(); err == nil {
		check("会话卡", "mnemo card build（maintain 会顺手建）", with, newestCardAt(db, total))
	}
	// Doc2Query 只能靠离线生成 + import 进来（成本≈0 但要跑免费通道），重建库不会重算。
	// 它没了不会报错，只会让复述类召回悄悄掉一半（实测 hit@8 34→11），所以单独提示一句。
	// 门槛比别的派生层宽（50%）：它是离线生成的通道，本来就不追新会话，覆盖一半以上算正常；
	// 真正要抓的是"整层没了"（重建库后典型）和"只剩零头"。
	// checkEmbedLayer / checkCapabilityHealth / checkRerankLayer 不依赖会话数据，
	// 统一由 capLayerCheck 在外层无条件调用（库为空时也要报被总开关关掉的能力）。
	// 英文合成问（§62）：中文模板/doc2query prompt 让英文查询在 base 档没有"预先写好的说法"，
	// base 英文复述只有 7/14/20（pro 42/50/52 全靠向量路）。有了这条数字，缺口才是可执行的。
	if en, covered, enQ, err := db.EnglishCoverage(); err == nil && en > 0 {
		// 关键词通道的缺口数只从候选条件来（store.EnSynthBacklog）：与 `mnemo synth export --lang en`
		// 导出的条数同源，否则"报缺 62、实际能导 40"又是一个假数字。
		// 注意两个数口径不同：covered 数的是"有任何英文行"（含 doc2query 写成英文的），
		// backlog 数的是"还没有 doc2query-en 关键词"的会话，所以 backlog 通常大于 en-covered。
		backlog, _ := db.EnSynthBacklog()
		hint := ""
		if backlog > 0 {
			hint = fmt.Sprintf("；关键词通道待补 %d 会话（mnemo synth export --lang en）", backlog)
		}
		switch {
		case covered == 0:
			warn("英文合成问 0 条（%d 个英文会话都没有英文提问）→ 英文查询在 base 档只能靠字面匹配（实测 hit@1 12%%，pro 档 70%%）%s", en, hint)
		case covered*2 < en:
			warn("英文合成问 %d 条，只覆盖 %d/%d 个英文会话%s（base 档英文复述靠它）", enQ, covered, en, hint)
		default:
			ok("英文合成问 %d 条，覆盖 %d/%d 个英文会话%s", enQ, covered, en, hint)
		}
	}
	if n, builtAt, err := db.QueryCoverage("doc2query"); err == nil {
		// 待补数必须与 `synth export` 的候选条件同源（store.Doc2QueryBacklog）——
		// “报告缺 95 个”与“导出了 95 个”对不上就又是一个假数字。
		backlog, _ := db.Doc2QueryBacklog()
		// 这一层的覆盖率**一律只打印、不报警**（2026-12-09）：
		// §78 实测"补 76 个会话（532 条）→ xling −2 / notes −1"并已回滚，所以"缺 X%"
		// 不是可行动的问题 —— 而 warn 行的语义是"有动作要做"。以前的 missing>0.5 与
		// backlog*5>total 两条 warn 会永久挂着一条催办提示，催一次花一次免费通道的钱、换来掉分。
		// 仍然每轮打印一行：它要能回答"这一层还在不在用"（整层没了 n==0，措辞不同）。
		switch missing := float64(total-n) / float64(total); {
		case n == 0:
			fmt.Fprintln(out, "· Doc2Query 未导入（复述/释义类召回会明显变差；要的话：mnemo synth export → 离线生成 → synth import）")
		case missing > 0.5:
			fmt.Fprintf(out, "· Doc2Query 覆盖 %d/%d 个会话（缺 %.0f%%）—— §78 已裁定不补（补了掉分），只作覆盖率参考\n",
				n, total, missing*100)
		default:
			ok("Doc2Query 合成问 覆盖 %d/%d 个会话（%s构建）", n, total, agoText(builtAt))
		}
		if backlog > 0 && n > 0 {
			fmt.Fprintf(out, "· Doc2Query 待补 %d 个会话（base 档唯一的复述类通道；§78 已裁定不补：补了会掉分，只作覆盖率参考）\n", backlog)
		}
	}
}

// checkEmbedLayer pro 档的 embedding 体检：拷的是"档位说好的能力能不能真的用上"。
//
// 三种要报的情况：① tier=pro 但服务连不通（召回会静默退化成 base，用户却以为有语义能力）；
// ② 线上服务但 key 没设（每次都会 401，白付延迟）；③ 库里向量是用别的模型建的（整条路会被闸掉）。
func checkEmbedLayer(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	if !tier.Usable(db, "vector-embed") {
		// Usable 为假不只因为 base 档：也可能是被总开关显式关掉（那种情况切 pro 也不生效）。
		// 被总开关关掉必须出 ⚠（计入 problems / 退出码非零）：同类的 rerank-local 在
		// checkRerankLayer 里也是 warn，这里只打中性 · 行会让这条 kill 静默消失
		// （2026-12-30 审查 · class=kill-warn-dropped）。derivedGapCheck 已让出这一条，不会重复计。
		if reason := tier.KillReason("vector-embed"); reason != "" {
			warn("会话向量 未启用：%s", reason)
			return
		}
		// base 档不调模型是铁律，但如果库里已经建好向量，用户其实是“只差一个开关”：
		// 新口径实测（2026-11-25）复述 60 题 @1/@3/@8 = 13/22/35 → 21/44/52，
		// needles 669 不动、xling 67→68，主链路 p50/p95 = 29/34 ms。
		// 只提示，不自动改档 —— 改档等于替用户推翻“零模型”的承诺。
		// 「base 档不调模型、这条路没开」这句结论已由 derivedGapCheck 的覆盖率行说，
		// 这里只给切档后的收益与命令（两行重复同一句会被当成刷屏，2026-12-29 审查）。
		if n, _, err := db.VectorCoverage(); err == nil && n > 0 {
			fmt.Fprintf(out, "· 库里有 %d 个会话向量：切 pro 后复述类 @1 13→21、@8 35→52（p95 34 ms）→ %s\n",
				n, "mnemo init --tier pro")
		}
		return
	}
	cfg := retrieve.ResolveEmbed(db)
	kind := "本地"
	if cfg.Remote() {
		kind = "线上"
	}
	// 目标都没填就不探活：拿空 URL 去 Ping 只会把错误信息引向“服务挂了”，
	// 而真实原因是“没配”（2026-11-28：setup --tier pro 不配 embed 时会静默退化）。
	if !cfg.Configured() {
		warn("tier=pro 但 embedding 目标没配（没有内置默认值）：召回会退化成 base 档 → %s",
			"mnemo model set embed_url http://127.0.0.1:18201；mnemo model set embed_model <模型名>")
		return
	}
	if cfg.Remote() && cfg.Key == "" {
		// 不再探活：能连上也没用，真实调用会 401 —— 报"连得上"反而误导
		warn("pro 档 embedding 是线上服务但 %s 没设置（真实调用会 401，召回静默退化成 base）", cfg.KeyEnv)
		return
	}
	client := vector.New(cfg.URL, cfg.Model, 3*time.Second).WithKey(cfg.Key)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx); err != nil {
		warn("pro 档 embedding 不可用（%s %s %s）：%v → 召回会退化成 base 档", kind, cfg.URL, cfg.Model, err)
		return
	}
	ok("pro 档 embedding %s %s · %s", kind, cfg.URL, cfg.Model)
}

// vectorLayerCheck 会话向量层的「换模型」体检四件（卡 20261228-2313）：
//
//  1. 表内混着多个模型（maintain 自动增量重建的过渡态）—— LoadVectors 直接报错、召回向量路整条关闭；
//  2. embed_model 配置 ≠ 库内模型 —— 同样是整路关闭，但旧实现只在 Ping 成功之后才比，服务不可用时看不到这条；
//  3. 还有旧 f32 段没迁成 int8 —— 读能读（进内存折成 int8），但落盘占 4 倍字节、预算更早截断；
//  4. 64 MB 预算装不下全量 —— 被截掉的是最旧会话（整会话截断），覆盖 100% 只是巧合。
//
// 四条都是「静默降级」型缺陷（召回悄悄变差、不报错），所以必须能单独成行告警。
func vectorLayerCheck(warn, ok func(string, ...any), db *store.DB) {
	models, err := db.VectorModels()
	if err != nil || len(models) == 0 {
		return // 没建向量：derivedGapCheck 已报「未启用」（表缺失也由它报读不了）
	}
	if !tier.Usable(db, "vector-embed") {
		// base 档不走向量路（只走词法路）：checkEmbedLayer 已提示「库里有向量但这条路没开」，
		// 这里再报「向量路被闸掉/要重建」会与它自相矛盾，还把 base 档体检无端计成问题。
		return
	}
	// 本函数内的 warn/ok 互斥：发过任何一条 ⚠ 后就不能再打「✓ … 全量覆盖」
	// （否则同一段输出里上面写「向量路已整条关闭」、下面写「✓ 全量覆盖」，2026-12-29 审查）。
	warned := false
	w := func(f string, a ...any) {
		warned = true
		warn(f, a...)
	}
	if len(models) > 1 {
		parts := make([]string, 0, len(models))
		for _, m := range models {
			parts = append(parts, fmt.Sprintf("%s×%d", m.Model, m.Rows))
		}
		w("session_vectors 混着 %d 个模型（%s）：不同向量空间不能混算，召回向量路已整条关闭 → mnemo vector build --rebuild",
			len(models), strings.Join(parts, " · "))
	} else {
		if cfg := retrieve.ResolveEmbed(db); cfg.Model != "" && cfg.Model != models[0].Model {
			w("embed_model 配置是 %s，但 session_vectors 是 %s 建的（%d 段）：召回向量路会被静默闸掉（退回词法路）→ mnemo model set embed_model %s，或按新模型重建 mnemo vector build --rebuild",
				cfg.Model, models[0].Model, models[0].Rows, models[0].Model)
		}
		// 同模型下混维度：sessionVecHeader 遇 dims>1 直接报错 → 向量路整条关闭（与混模型同性质）。
		// 放在「单模型」分支里：混模型时 VectorDims 同样 >1，两条叠报既重复又把「同模型下」说成假话。
		if dims, derr := db.VectorDims(); derr == nil && dims > 1 {
			w("session_vectors 同模型下混着 %d 种维度（%s）：不同向量空间不能混算（换模型/增量重建的过渡态），召回向量路已整条关闭 → mnemo vector build --rebuild", dims, models[0].Model)
		}
	}
	n8, nf32, other, ferr := db.VectorForms()
	if ferr == nil && nf32+other > 0 {
		w("会话向量还有 %d 段旧 f32 + %d 段字节长度异常未迁成 int8（落盘占 4 倍字节，预算更早截断）→ mnemo vector build --rebuild", nf32, other)
	}
	plan, perr := db.VectorBudgetPlan(retrieve.VectorMaxBytes)
	if perr != nil {
		return
	}
	if plan.DroppedSessions > 0 {
		w("会话向量超出 %d MB 预算：向量路只覆盖 %d/%d 段（%d/%d 个会话），丢的是 %d 个最旧会话的 %d 段（整会话截断）→ 见 docs/实测与基线.md「换 embedding 模型 runbook」（降维 / 提预算 / 缩语料）",
			retrieve.VectorMaxBytes>>20, plan.KeptRows, plan.TotalRows, plan.KeptSessions, plan.TotalSessions, plan.DroppedSessions, plan.DroppedRows)
		return
	}
	if warned {
		return // 已经报了 ⚠：不能再打「✓ … 全量覆盖」自相矛盾
	}
	ok("会话向量编码 int8 %d 段 · 旧 f32 %d 段 · %d MB 预算内全量覆盖 %d/%d 段",
		n8, nf32, retrieve.VectorMaxBytes>>20, plan.KeptRows, plan.TotalRows)
}

// rerankGateName 当前重排闸门（体检里报给人看：默认 lex）。
func rerankGateName() string {
	if strings.TrimSpace(os.Getenv("MNEMO_RERANK_GATE")) == "trgm" {
		return "trgm（只有子串命中才跳过）"
	}
	return "lex（首名有词法命中就不重排）"
}

// checkRerankLayer 重排通道体检：开了就必须连得上。
//
// 为什么必须报：cross-encoder 通道是**失败放行**的（服务挂了/超时都退回原顺序），
// 好处是召回不会坏，坏处是"以为开着、其实一直在放行"—— 没这条体检，
// 用户只能从"复述题怎么没涨"里猜。默认关（MNEMO_RERANK_URL 空）时一行都不打。
func checkRerankLayer(warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	url := strings.TrimSpace(os.Getenv("MNEMO_RERANK_URL"))
	if url == "" {
		return
	}
	if !tier.Usable(db, "rerank-local") {
		if reason := tier.KillReason("rerank-local"); reason != "" {
			warn("配了 MNEMO_RERANK_URL（%s）但 %s：重排通道不生效", url, reason)
		} else {
			warn("配了 MNEMO_RERANK_URL（%s）但档位是 base：重排通道不生效（pro 档才允许调模型）", url)
		}
		return
	}
	// 外发闸：非本机地址默认被拦（一个包都不发）。这里必须报 —— 否则用户会以为"重排开着、
	// 只是没涨"，而实际是根本没发请求（与"服务不可用"是两件事，处置完全不同）。
	if !retrieve.RerankRemoteAllowed(url) {
		warn("重排地址是**远端**（%s）且未显式开启外发：请求一个都不发，重排静默放行原顺序。\n"+
			"    请求体是用户原句 + 会话标题 + 命中片段（≤20 段 × 240 B）—— 确认要发就设 MNEMO_RERANK_REMOTE=1",
			url)
		return
	}
	if remote := !retrieve.RerankIsLocal(url); remote {
		// 开了就明确说"在往机器外发"，并且每次 doctor 都提醒（这条不能只在第一次说）。
		warn("重排**在往机器外发**（%s · MNEMO_RERANK_REMOTE=1）：每次非精确查询发出用户原句 + ≤20 段 × 240 B 标题/片段",
			url)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(url, "/rerank")+"/health", nil)
	if err == nil {
		if res, rerr := http.DefaultClient.Do(req); rerr == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				ok("重排通道：%s（只动头部名次；闸门 %s，超时/挂了自动放行原顺序）", url, rerankGateName())
				return
			}
			err = fmt.Errorf("health=%d", res.StatusCode)
		} else {
			err = rerr
		}
	}
	warn("配了 MNEMO_RERANK_URL（%s）但服务不可用：%v → 重排静默放行，等于没开", url, err)
}

// checkRedactHealth 隐私体检：入库打码开着吗、存量明文扫到哪了。
//
// 两条要报的：① 打码被关了（MNEMO_REDACT=0）—— 那之后新事件里的 key 会原样进库，
// 再顺着注入/同步/备份泄出去；② 存量扫描累计命中 > 0 —— 说明“打码上线之前”的老文本
// 还有明文，需要用户拍板跑 `mnemo redact --apply`（改写数据，不自作主张）。
func checkRedactHealth(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	if !redact.Enabled() {
		warn("%s：新会话里的 key/token 会原样进库（老库靠 mnemo redact 清）", redactEnabledNote())
		return
	}
	upto, hits, at, err := db.RedactProgress()
	if err != nil {
		return
	}
	total, _ := db.CountsNow()
	switch {
	case at == 0:
		fmt.Fprintf(out, "· 敏感串：%s；存量未扫过（维护会每轮扫 5000 条，或 mnemo redact）\n", redactEnabledNote())
	case hits > 0:
		warn("敏感串：已扫到事件 #%d/%d，累计命中 %d 处明文 → mnemo redact（先看）→ mnemo redact --apply", upto, total.Events, hits)
	case upto < total.Events:
		fmt.Fprintf(out, "· 敏感串：%s，已扫 %d/%d 事件、未命中（%s）\n", redactEnabledNote(), upto, total.Events, agoText(at))
	default:
		ok("敏感串：%s，存量已扫完 %d 事件、未命中（%s）", redactEnabledNote(), upto, agoText(at))
	}
}

// checkNotesHealth 笔记层体检：条数分布 + bigram 缺失 + 两张 FTS 与内容表是否一致。
//
// 0 条不算问题（很多人不用笔记），但"有行没 bigram / FTS 与表不一致"必须报：
// 那会让中文查询静默查不到笔记，而 `status` 只显示条数，看不出来。
func checkNotesHealth(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	h, err := db.NotesHealth()
	if err != nil {
		warn("读笔记健康度失败：%v", err)
		return
	}
	if h.Total == 0 {
		fmt.Fprintln(out, "· 笔记 0 条（写一条：mnemo note add --kind decision -- \"结论\"）")
		return
	}
	ok("笔记 %d 条（accepted %d / 待定 %d / 已取代 %d）", h.Total, h.Accepted, h.Pending, h.Superseded)
	if h.Pending > 0 {
		fmt.Fprintf(out, "  · %d 条待定笔记不参与召回：mnemo note review（y 接受 / n 拒绝）\n", h.Pending)
	}
	// 自动提炼的真实成绩单：propose 出来的一批里，人接受了几条。
	// 这是唯一能证明"这一步有用"的数字（机器自评的置信度不算）。
	if pr, ac, rj, err := noteProposeStats(db); err == nil && pr+ac+rj > 0 {
		rate := ""
		if ac+rj > 0 {
			rate = fmt.Sprintf("，接受率 %.0f%%（%d/%d 已裁决）", float64(ac)/float64(ac+rj)*100, ac, ac+rj)
		}
		fmt.Fprintf(out, "  · 自动提炼：待定 %d / 已接受 %d / 已拒绝 %d%s\n", pr, ac, rj, rate)
	}
	if h.NoBigram > 0 {
		warn("%d 条笔记缺 text_bigram（中文查询搜不到它们）→ mnemo note reindex", h.NoBigram)
	}
	// 关系层的覆盖率（v15）：声明边是“写结论时顺手说一句”的产物，只能慢慢长。
	//
	// 为什么放进 doctor 而不是只靠 `note rels --stats`：没人会主动看那个命令，
	// 而覆盖率是“关系当一等公民”这个方向唯一能自己证明自己的数字（方案 §4.5，门 15%）。
	// 不足门不报 warn（它不是错，只是还没长够）。
	if st, err := db.NoteRelStats(); err == nil {
		if st.Total == 0 {
			fmt.Fprintln(out, "· 笔记关系 0 条（写结论时顺手声明：mnemo note add --rel \"supersedes:12\" --evidence \"…\"）")
		} else {
			rate := 0.0
			if st.Accepted > 0 {
				rate = float64(st.Notes) / float64(st.Accepted)
			}
			goal := "目标 15%"
			if rate >= 0.15 {
				goal = "已过 15% 目标"
			}
			fmt.Fprintf(out, "  · 声明关系 %d 条（失效 %d），覆盖 %.1f%% 的 accepted 笔记（%s）：mnemo note rels --stats\n",
				st.Total, st.Stale, rate*100, goal)
			if st.NoEvidenc > 0 {
				warn("%d 条声明关系缺证据（写路径拒收缺证据的边，出现就是被手改过）", st.NoEvidenc)
			}
		}
	}
	if h.FTSUnchecked {
		// 只读连接（GUI）查不了这一项：明写"没查"，不要让人误读成"查过没问题"。
		fmt.Fprintln(out, "· 笔记 FTS 一致性未检查（只读连接：integrity-check 需要写连接）→ mnemo doctor")
	} else if len(h.FTSDesync) > 0 {
		warn("笔记索引与表不一致：%v → mnemo note reindex", h.FTSDesync)
	}
}

// checkDocLayer 文档层体检：只报"有没有索引"，并且**必须**说明它默认不参与召回。
//
// 这一行是"默认关"的可观察性保证：人能看到已索引多少，但不会被误导成"它现在在生效"。
func checkDocLayer(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	st, err := db.DocStats()
	if err != nil {
		return
	}
	if st.Docs == 0 {
		fmt.Fprintln(out, "· 文档层：未索引（mnemo doc index <dir>；索引了也不参与召回，需 MNEMO_PRIOR_DOC）")
		return
	}
	// 现状（2026-11-24 起）：命中默认**挂尾**（不占排名），提问式查询才挂，注入永不读。
	var state string
	tail := strings.TrimSpace(os.Getenv("MNEMO_DOC_TAIL"))
	mix := strings.TrimSpace(os.Getenv("MNEMO_PRIOR_DOC"))
	switch {
	case tail == "0" || strings.EqualFold(tail, "off"):
		state = "尾部参考已关（MNEMO_DOC_TAIL=0）：仅 doc find 可查"
	case mix != "" && mix != "0":
		state = "混排模式（MNEMO_PRIOR_DOC=" + mix + "）：会占排名，实测拖累精确集，仅作实验"
	default:
		state = "默认：提问式查询挂尾部参考（不占排名、注入不读）；关掉用 MNEMO_DOC_TAIL=0"
	}
	fmt.Fprintf(out, "· 文档层：%d 文件 / %d 段 · %s\n", st.Docs, st.Chunks, state)

	// A2：文档段向量的覆盖。只在 pro 档报 —— base 档本来就不许调模型，报了只会制造噪音。
	//
	// 为什么值得一行（2026-11-29）：这条路的失败形态是"跨语言问查不到"，
	// 用户会把它归因成"向量没用"，而不是"pro 开了但没建向量"。0% 必须是可见的。
	if docVectorOn(db) {
		with, total, err := db.DocVectorCoverage("")
		if err != nil || total == 0 {
			return
		}
		models, _ := db.DocVectorModels()
		switch {
		case with == 0:
			warn("文档段向量 0/%d 段：pro 档已开但没建 → 跨语言提问（英文问中文文档）只能靠字面匹配 → mnemo vector build --kind doc", total)
		case with < total:
			ok("文档段向量 %d/%d 段（%d 个模型）：缺的是新索引的段 → mnemo vector build --kind doc（maintain 会顺手补）", with, total, len(models))
		default:
			ok("文档段向量 %d/%d 段（%d 个模型）", with, total, len(models))
		}
	}
}

// checkProjectNormalized project 归一化体检（B0 / v14）。
//
// 为什么值得占一行：写路径没走 Normalize 是**现存缺陷**，而它的表现是"项目偏向静默失效"——
// 不报错、不告警，只是笔记/事实的排序不再偏向当前项目。回填（`mnemo db normalize-projects`）
// 之后这一行应变成 0；回填是可选作业，所以非 0 只算 warn 而不是 problem（不阻断使用）。
func checkProjectNormalized(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	total, sample, err := db.NonNormalizedProjects(3)
	if err != nil {
		return
	}
	if total == 0 {
		ok("project 已规范化（sessions/facts/notes/cards 无待回填）")
		return
	}
	var parts []string
	for _, it := range sample {
		parts = append(parts, fmt.Sprintf("%s #%s %s→%s", it.Table, it.ID, truncRunes(it.From, 24), it.To))
	}
	warn("%d 条 project 还不规范（样本：%s）→ mnemo db normalize-projects --dry 先看，--apply 真改",
		total, strings.Join(parts, "；"))
}

// checkPagesHealth 页层体检：条数 + bigram 缺失 + 成员会话失效 + stale。
//
// 页的问题是"静默失效"：成员会话被清理之后，页还能被召回、点进去却是空的。
// 0 条不算问题（页本来就该是少数）。
func checkPagesHealth(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	h, err := db.PagesHealth()
	if err != nil {
		warn("读页层健康度失败：%v", err)
		return
	}
	if h.Total == 0 {
		fmt.Fprintln(out, "· 页 0 条（写一页：mnemo page add --question '…' --content '…' --sessions <id>）")
		return
	}
	ok("页 %d 条（stale %d）", h.Total, h.StaleCount)
	if h.NoBigram > 0 {
		warn("%d 页缺 text_bigram（中文查询搜不到）→ mnemo page reindex 需要一次重建", h.NoBigram)
	}
	if h.NoSessions > 0 {
		warn("%d 页没有成员会话（命中后无从下钻）", h.NoSessions)
	}
	if len(h.StaleSession) > 0 {
		warn("页指向已不存在的会话：%v（用 mnemo page edit 修成员列表）", h.StaleSession)
	}
}

// checkFactsHealth 事实层（§93）：只进 reflect，**不参与召回排名**。
//
// 所以"一条都没有"只在**能力开着**时才是问题（说明抽了没导入，或者压根没跑）；
// 能力关着时连提示都不给 —— 默认关的能力不该在体检里占一行。
func checkFactsHealth(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	total, active, sessions, err := db.FactStats()
	if err != nil {
		return
	}
	enabled := modelcfg.Enabled(db, "fact-extract")
	switch {
	case total == 0 && enabled:
		warn("已经开了事实层（fact-extract）但一条事实都没有 → mnemo fact build --export /tmp/f.jsonl（两段式，见 §93）")
	case total == 0:
		return // 能力关着 = 没启用，不占版面
	case sessions < 20:
		fmt.Fprintf(out, "· 事实 %d 条（active %d）· 只覆盖 %d 个会话 —— 它只服务 reflect 的证据段，不追覆盖率\n",
			total, active, sessions)
	default:
		ok("事实 %d 条（active %d）· 覆盖 %d 个会话", total, active, sessions)
	}
}

// checkMemoryHealth 结论层的机械核验（`mnemo note verify` 的同一份判断）。
//
// 为什么放进体检：错误记忆最坏的地方不是写错一次，而是错的结论一直以"真值"参与召回 ——
// 模型照着它做事，新的错误又写成笔记。写路径已经很保守（pending + 来源 + 人工 accept），
// 唯独"过期之后谁来发现"这一环以前是空的。这里只报机械可判的两类（来源会话没了、
// 结论里的路径没了），判不了的交给 `note review` 抽样问人。
func checkMemoryHealth(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	root, _ := os.Getwd()
	issues, err := db.AuditNotes(500, root)
	if err != nil {
		return // 老库缺列之类的读错误：别在这里加一条噪声（schema 体检另有其人）
	}
	// 只把"对不上现实"的那一档当问题；"没核验过"在 v18 之前写的笔记里是全量的（真库 329 条），
	// 混进来会让真正要处理的那 15 条被淹掉。
	var hard []store.NoteIssue
	soft := 0
	for _, it := range issues {
		if it.Hard() {
			hard = append(hard, it)
		} else {
			soft++
		}
	}
	if len(hard) == 0 {
		if soft > 0 {
			fmt.Fprintf(out, "· 结论层 %d 条没核验过（没有来源引文）→ mnemo note verify --unverified\n", soft)
		}
		return
	}
	orphan, stale, mismatch := 0, 0, 0
	for _, it := range hard {
		switch it.Code {
		case "orphan":
			orphan++
		case "stale-path":
			stale++
		case "quote-mismatch":
			mismatch++
		}
	}
	warn("结论层有 %d 条对不上现实（来源没了 %d · 路径没了 %d · 引文对不上 %d）→ mnemo note verify 看清单",
		len(hard), orphan, stale, mismatch)
	for i, it := range hard {
		if i >= 3 {
			fmt.Fprintf(out, "  · 还有 %d 条，跑 `mnemo note verify` 自己看\n", len(hard)-3)
			break
		}
		fmt.Fprintf(out, "  #%d [%s] %s\n", it.NoteID, it.Code, oneLine(it.Text, 60))
	}
}

// layerReportedKill 这个能力的总开关关闭已由对应层体检以 ⚠ 报过（checkEmbedLayer 的会话向量行 /
// checkRerankLayer 的重排行），能力层就不再重复报一条 ⚠（计两遍 problems）。
// 前提是层体检确实 warn：只打中性 · 行的层体检不能让出这一条（class=kill-warn-dropped）。
func layerReportedKill(key string) bool {
	switch key {
	case "vector-embed":
		return true
	case "rerank-local":
		// checkRerankLayer 只在配了 MNEMO_RERANK_URL 时才报（没配 = 重排通道本来就没开）
		return strings.TrimSpace(os.Getenv("MNEMO_RERANK_URL")) != ""
	}
	return false
}

// checkCapabilityHealth 能力层体检：把"开关 / 档位 / 通道 / 派生数据"四件事对一遍。
//
// 为什么不与 checkXxxHealth 合并：那几条各自看**一层的健康度**（向量覆盖率、页的 bigram、
// 事实的条数…），这里看的是**能力的四要素是否互相矛盾**。三种矛盾只有这里看得见：
//
//	① 开关开着但档位不允许 —— 今天 `mnemo model off rel-extract` 那种死键的另一半：
//	   开关写着 1，base 档下永远不执行，人会以为"我开了它"。
//	② 开关开着但没通道 —— LLM 类能力没配 llm_cmd/端点，跑起来只会报错或空转。
//	③ 档位允许、数据都在、只差一个开关 —— 与 checkEmbedLayer 里那条"库里已有向量"同源，
//	   这里把它推广到文档段向量 / 事实 / 页 / 会话卡。
//
// 判据全部来自 tier 与 modelcfg：这里不写"这个能力要不要模型/要不要 pro"，只读表。
func checkCapabilityHealth(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	t := tier.Resolve(db.Tier())
	// 被 `MNEMO_CAP_<KEY>=0` 关掉的**所有**能力都要出 ⚠ —— 含零模型能力（fts / notes /
	// synth-template / page / doc / sync…）。它们不在 modelcfg.Caps（那只是 pro 能力）里，
	// 只在下面遍历 ProCaps 时看会整类静默（2026-12-30 审查 · class=kill-warn-dropped · high）。
	// 已由各自层体检以 ⚠ 报过的键（layerReportedKill）让位，同根因不出两行。
	for _, c := range tier.All() {
		if !tier.Killed(c.Key) || layerReportedKill(c.Key) {
			continue
		}
		warn("能力 %s", tier.KillReason(c.Key))
	}
	caps := modelcfg.Caps(db)
	// 数据探测器：只给"有现成 coverage 函数"的能力登记，其余能力不追覆盖率（它们的数据在各层的
	// checkXxxHealth 里已经报了，重复报两个 ⚠ 只会让人以为坏了两处）。
	// 只登记"这条能力自己产出的数据"：向量段、事实。
	// 页与会话卡不在此列 —— 它们的条数由零模型的路（page build / card build）产出，
	// 模型能力只改正文与首屏，拿条数说"只差一个开关"是假因果（2026-12-04 试过，报出来就是误导）。
	// vector-embed 也不在这里：它的"差一个开关"由 checkEmbedLayer 报（连带说清开档后能涨多少）。
	data := map[string]dataProbe{
		"doc-vector": {"段", func() (int, error) { n, _, err := db.DocVectorCoverage(""); return n, err }},
		"fact-extract": {"条", func() (int, error) {
			n, _, _, err := db.FactStats()
			return n, err
		}},
	}
	var quiet []string // 一切正常的 pro 能力攒成一行，别刷屏
	for _, c := range caps {
		usable := tier.Allows(t, c.Key)
		switch {
		case !usable:
			// 总开关 `MNEMO_CAP_<KEY>=0` 关掉的在函数开头已统一报过 ⚠（含零模型能力），
			// 不再归因 base 档、也不再补第二条（2026-12-30 审查 · class=duplicate-kill-report）。
			if tier.KillReason(c.Key) != "" {
				continue
			}
			// 只报"用户以为开了它"这一种：显式打开 + 档位不允许。
			// 默认值就是 true 的能力（doc-vector）在 base 档下不算误解，报了等于每天一条噪音。
			if c.Enabled && modelcfg.ExplicitOn(db, c.Key) {
				warn("能力 %s 开着，但当前档位（%s）下它一次都不会跑 → 要么 mnemo model off %s，要么 mnemo init --tier pro",
					c.Key, t, c.Key)
			}
			continue
		case !c.Enabled:
			if n, unit := probeData(data, c.Key); n > 0 && usable {
				fmt.Fprintf(out, "· 能力 %s 关着，但它产出的数据都在（%d %s）：只差一个开关 → mnemo model on %s（先看 mnemo model ls 的配置行）\n",
					c.Key, n, unit, c.Key)
			}
			continue
		}
		// 开着且档位允许：查通道。
		if next := capChannelMissing(db, c); next != "" {
			warn("能力 %s 开着，但没有可用通道：%s", c.Key, next)
			continue
		}
		if n, _ := probeData(data, c.Key); n == 0 {
			warn("能力 %s 开着，但库里一条数据都没有（跑一次看看：%s）", c.Key, capBuildHint(c.Key))
			continue
		}
		quiet = append(quiet, c.Key)
	}
	if len(quiet) > 0 {
		ok("能力就绪：%s", strings.Join(quiet, " · "))
	}
}

// dataProbe 一条能力的"产出数据"探测器：数什么、单位是什么。
type dataProbe struct {
	unit string
	n    func() (int, error)
}

// probeData 数据条数；没登记探针的返回 -1（调用方按"不判断"处理，别把 -1 当 0 报"没有数据"）。
func probeData(m map[string]dataProbe, key string) (int, string) {
	p, ok := m[key]
	if !ok {
		return -1, ""
	}
	n, err := p.n()
	if err != nil {
		return -1, ""
	}
	return n, p.unit
}

// capChannelMissing 能力"开着但通道不可用"的下一步；空串 = 通道就绪或这项能力不需要通道。
//
// 与 llmauto.llmBlocked 同一批判据（那边是执行前拦，这里是体检时报），措辞对齐免得两边说法不一致。
func capChannelMissing(db *store.DB, c modelcfg.Capability) string {
	switch modelcfg.Probe(c.Probe) {
	case modelcfg.ProbeLLM:
		if !llmChannelReady(db) {
			return "mnemo model set llm_cmd '<命令> {in} {out}'，或 llm_endpoint + llm_model"
		}
	case modelcfg.ProbeEmbed:
		if cfg := retrieve.ResolveEmbed(db); !cfg.Configured() {
			return "mnemo model set embed_url <地址> + mnemo model set embed_model <模型名>"
		}
	}
	return ""
}

// capBuildHint 该能力"一条数据都没有"时该跑什么。
func capBuildHint(key string) string {
	switch key {
	case "vector-embed":
		return "mnemo vector build"
	case "doc-vector":
		return "mnemo vector build --kind doc"
	case "fact-extract":
		return "mnemo fact build --export /tmp/f.jsonl（两段式）"
	case "page-llm":
		return "mnemo page build"
	case "card-refine":
		return "mnemo card build"
	case "note-refine", "digest", "note-contradict", "rel-extract", "synth-generate", "deep-rerank":
		return "mnemo llm run --dry（看它会做什么）"
	}
	return "mnemo status"
}

// checkDeepCacheHealth 深挖缓存（§91）：**纯缓存**，没有条目是正常的
// （只有跑过 `mnemo deep cache` 或命中过 `--deep` 才会有）。
func checkDeepCacheHealth(out io.Writer, ok func(string, ...any), db *store.DB) {
	n, lastAt, err := db.DeepCacheStats()
	if err != nil || n == 0 {
		return
	}
	ok("深挖缓存 %d 条 · 最近构建 %s（命中时 --deep 不再发模型请求）", n, agoText(lastAt))
}

// killedCaps 当前被 `MNEMO_CAP_<KEY>=0` 关掉的能力（key + 环境变量名）。
//
// 放在 status 与 doctor 都能用的位置：这一行是"我明明开了却没跑"的第一嫌疑。
func killedCaps() []string {
	var out []string
	for _, c := range tier.All() {
		if tier.Killed(c.Key) {
			out = append(out, c.Key+"（"+tier.KillSwitchEnv(c.Key)+"=0）")
		}
	}
	return out
}

// tierMatrix 打印"这个档位能用/不能用哪些能力"。
//
// 为什么要打在 init 的输出里：档位边界最容易在**加新通道**的时候破 ——
// 有人加了一条调模型的路，却忘了它是 pro 能力。把表打出来，加错了一眼就能看见。
func tierMatrix(db *store.DB) string {
	t := tier.Resolve(db.Tier())
	var b strings.Builder
	base := len(tier.For(tier.Base))
	fmt.Fprintf(&b, "能力（tier=%s）：base 零模型 %d 项", t, base)
	if tier.IsPro(t) {
		fmt.Fprintf(&b, " + pro 独占能力 %d 项", len(tier.ProCaps()))
	}
	b.WriteString("\n")
	for _, c := range tier.All() {
		var mark string
		switch {
		case c.NeedsPro() && tier.Allows(t, c.Key):
			mark = "+  "
		case c.Kind.NeedsModel():
			mark = "✗  "
		case c.Default:
			mark = "·  "
		default:
			mark = "○  " // 零模型但默认关（实测无增益，保留供复验）
		}
		fmt.Fprintf(&b, "  %s%s\n", mark, c.Name)
	}
	return b.String()
}

func exitCode(problems int) error {
	if problems == 0 {
		return nil
	}
	return errStatus{problems}
}

type errStatus struct{ n int }

func (e errStatus) Error() string { return fmt.Sprintf("体检发现 %d 个问题", e.n) }

// ---- 小工具 ----

// parseSince 解析「只召回早于该时刻」的时间参数：支持 2006-01-02、2006-01-02 15:04、RFC3339。
func parseSince(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	// 相对时间（`7d` / `24h` / `2w`）：帮助里从很早以前就写着支持，实现一直只认绝对时间戳 ——
	// 六个命令（sync / recall / sessions / bench / note propose / note review）的 `--since`
	// 都从这里走，所以补在这一处（`parseWhen` 已有同一套逻辑，事项见 fact.go）。
	if t, err := parseWhen(s); err == nil {
		return t, nil
	}
	return 0, fmt.Errorf("看不懂的时间 %q（用 2006-01-02、RFC3339，或 7d / 24h / 2w）", s)
}

// effectiveTierOf 这次运行**实际**用的档位：MNEMO_TIER 优先于库里的 meta.tier。
//
// 为什么 --save 必须记实际档位（而不是 meta）：base 与 pro 各跑一次时，
// 记 meta 的话两行会撞成同一个 tier（后写的盖掉前写的），体检里就永远只剩一个档位，
// 而周报的两列看着像"都跑过了"。
func effectiveTierOf(db *store.DB) string {
	return string(tier.Resolve(tierOf(db)))
}

func tierOf(db *store.DB) string {
	v, err := db.MetaGet("tier")
	if err != nil || v == "" {
		return "base"
	}
	return v
}

func srcs2root(db *store.DB, id string) string {
	var root string
	_ = db.R().QueryRow(`SELECT root FROM sources WHERE id = ?1`, id).Scan(&root)
	return root
}

func agoText(ms int64) string {
	if ms == 0 {
		return "从未"
	}
	return humanAge(time.Duration(time.Now().UnixMilli()-ms)*time.Millisecond) + "前"
}

func srcState(s store.SourceHealth) string {
	if !s.Enabled {
		return "已停用"
	}
	if s.LastError != "" {
		return "上次失败：" + oneLine(s.LastError, 48)
	}
	if s.LastOKAt == 0 {
		return "从未成功索引"
	}
	return "正常"
}

func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1f 小时", d.Hours())
	default:
		return fmt.Sprintf("%.1f 天", d.Hours()/24)
	}
}

func humanBytes(n int64) string {
	const (
		kb = 1 << 10
		mb = 1 << 20
		gb = 1 << 30
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.2f GB", float64(n)/gb)
	case n >= mb:
		return fmt.Sprintf("%.0f MB", float64(n)/mb)
	case n >= kb:
		return fmt.Sprintf("%.0f KB", float64(n)/kb)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// missingCursorFiles 统计游标里有、磁盘上却没有的会话文件数。
func missingCursorFiles(cursorJSON string) (missing, total int) {
	var cur sources.Cursor
	if err := json.Unmarshal([]byte(cursorJSON), &cur); err != nil {
		return 0, 0
	}
	for path := range cur.Files {
		total++
		if _, err := os.Stat(path); err != nil {
			missing++
		}
	}
	return missing, total
}

// setupDoneCheck 起步验收：`mnemo setup` 之后这四项必须非零。
//
// 为什么单独一条：只配了 MCP 的用户最典型的症状就是"装上就没数据"，而那时候
// doctor 全绿（因为每一项都在"未启用"而不是"坏了"）。这条把"还没起步"与"坏了"分开。
// 注意这里**不用 warn**（不增 problems）："还没起步"不是缺陷，与"源停更/索引报错"
// 不是一类东西。doctor 的 exit code 要留给真正的坏消息，否则刚装完的人拿到非 0 退出码，
// 只会以为装挂了。
func setupDoneCheck(out io.Writer, ok func(string, ...any), db *store.DB, counts store.Counts) {
	var sources, cards, templates int
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM sources WHERE enabled = 1`).Scan(&sources)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM cards`).Scan(&cards)
	_ = db.R().QueryRow(`SELECT COUNT(*) FROM session_queries WHERE source = 'template'`).Scan(&templates)
	missing := []string{}
	if sources == 0 {
		missing = append(missing, "采集源")
	}
	if counts.Sessions == 0 {
		missing = append(missing, "会话")
	}
	if templates == 0 {
		missing = append(missing, "模板问")
	}
	if cards == 0 {
		missing = append(missing, "会话卡")
	}
	if len(missing) > 0 {
		fmt.Fprintf(out, "· 起步没走完：缺 %s → 跑一次 mnemo setup（探测源 + 首索引 + 写 MCP 配置）\n",
			strings.Join(missing, "/"))
		return
	}
	ok("起步完成：源 %d · 会话 %d · 模板问 %d · 会话卡 %d", sources, counts.Sessions, templates, cards)
}

// checkDeadTables 老库里残留的零引用表（2026-11-25 squash 之前的产物）。
//
// 为什么要报：这些表没有任何代码读写，但会让"库为什么这么大"变成玄学；
// 一条 `mnemo db compact` 就能清掉。新库里它们根本不存在，所以只在老库上出现。
func checkDeadTables(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	var n int
	for _, t := range deadTables {
		var one int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?1`, t).Scan(&one); err == nil && one > 0 {
			n++
		}
	}
	if n == 0 {
		return
	}
	warn("库里有 %d 张零引用表（squash 之前的残留，无代码读写）→ mnemo db compact（可加 --vacuum）", n)
	_ = out
	_ = ok
}

// checkBinaryMismatch "另一个 mnemo 二进制动过这个库"与"PATH 里的 mnemo 不是当前这个"。
//
// 为什么两条都要（2026-11-26 事故的根因）：`~/.pi/agent/extensions/mnemo-inject.ts` 默认拿
// `~/.local/bin/mnemo`（旧构建、schema v8）每轮 inject，而 inject 会 spawn maintain（写连接）
// → 旧二进制的迁移链把库升到 v8、删掉 session_vectors、改写 meta.schema_version，
// pro 档英文/复述召回从 43/51/54 掉到 7/14/20。库本身看不出异常（表都还在，只是少了一张）。
func checkBinaryMismatch(out io.Writer, warn func(string, ...any), db *store.DB) {
	var uv int
	if err := db.R().QueryRow(`PRAGMA user_version`).Scan(&uv); err == nil && uv > store.SchemaVersion {
		warn("库的 schema 版本 %d 比本二进制期望的 %d 新 —— 另有 mnemo 构建动过这个库（检查 MCP/钩子配置里指的命令）→ 用对应版本处理，或用 mnemo db compact 对齐后再跑 mnemo db repair",
			uv, store.SchemaVersion)
		return
	}
	// PATH 里第一个 mnemo 是不是"就是本进程"：不是的话，任何裸 `mnemo …` 调用都会走那个版本。
	self, err1 := os.Executable()
	onPath, err2 := exec.LookPath("mnemo")
	if err1 != nil || err2 != nil || self == "" || onPath == "" {
		return
	}
	si, err1 := os.Stat(self)
	pi, err2 := os.Stat(onPath)
	if err1 != nil || err2 != nil || os.SameFile(si, pi) {
		return
	}
	fmt.Fprintf(out, "· PATH 里的 mnemo 指向 %s（与当前运行的 %s 不是同一个）—— 裸 `mnemo` 调用与钩子默认值会走那个版本，schema 不一致时会改库 → 用绝对路径或 export MNEMO_BIN\n",
		onPath, self)
}

// checkEntryChain 真机链路对照：钩子 / MCP 配置 / PATH / 安装位 / 本进程各指向哪个二进制、哪个版本。
//
// 为什么要它（2026-12-06 实测）：三个入口跑三个不同二进制 —— 安装位 ~/.local/bin/mnemo = v0.4.4
// （落后 HEAD 36 个提交）、仓库 ./mnemo = dev、bin/mnemo = dev；MCP 的 command 与钩子各指一边。
// 而 doctor 本来只能看到「本进程」这一格，于是「本地全绿、真机在跑旧版」这种偏差永远发现不了。
// 开发构建（version 还是 0.0.1-dev）不参比：它本来就不该在真机链路上，只提示一句。
func checkEntryChain(out io.Writer, warn func(string, ...any), ok func(string, ...any), home, dbPath string) {
	self, _ := os.Executable()
	type row struct{ label, bin, ver string }
	var rows []row
	idx := map[string]int{} // 同一路径只占一行：标签合并（PATH 与安装位常常就是同一个文件）
	add := func(label, bin string) {
		if bin == "" {
			return
		}
		if i, ok := idx[bin]; ok {
			rows[i].label += "/" + label
			return
		}
		// 先判自指再探版本：自指时去 exec 自己会把测试二进制递归跑起来
		// （2026-12-26 实测：go test 里 source 一个 doctor 用例就能把 load avg 拉到 500）。
		ver := ""
		if self != "" && sameFile(bin, self) {
			ver = selfVersionLine()
		} else {
			ver = binVersionLine(bin)
		}
		idx[bin] = len(rows)
		rows = append(rows, row{label, bin, ver})
	}
	add("本进程", self)
	if p, err := exec.LookPath("mnemo"); err == nil {
		add("PATH", p)
	}
	add("安装位", resolveInstallBin(home))
	if b, err := os.ReadFile(hookPath(home)); err == nil {
		hook := string(b)
		add("注入钩子", hookRenderedBin(hook))
		// 库也要对得上：钩子查一个库、MCP/CLI 查另一个库，召回看着能用只是少了全部语料。
		if hdb := hookRenderedConst(hook, "RENDERED_DB"); hdb != "" && !sameFile(hdb, dbPath) {
			warn("注入钩子里的库是 %s，本次体检的库是 %s → 两边不一致（注入与 MCP/CLI 各查各的）→ mnemo setup --force-hook",
				hdb, dbPath)
		}
	}
	for _, m := range mcpCommands() {
		add("MCP("+m.Label+")", m.Bin)
	}

	var b strings.Builder
	for _, r := range rows {
		ver := r.ver
		if ver == "" {
			ver = "版本取不到"
		} else if i := strings.Index(ver, " ("); i > 0 {
			ver = ver[:i] // 只显示版本号：schema 那一行由别的检查项负责，别在这里说两遍
		}
		fmt.Fprintf(&b, "· %s → %s（%s）\n", r.label, r.bin, ver)
	}
	if version == "0.0.1-dev" || version == "" {
		fmt.Fprintf(out, "· 入口：当前跑的是开发构建（不在真机链路上）；真机入口 = %s\n",
			resolveInstallBin(home))
		fmt.Fprint(out, b.String())
		return
	}
	var diff []string
	for _, r := range rows {
		if r.ver != "" && r.ver != selfVersionLine() {
			diff = append(diff, r.label+"="+r.ver)
		}
	}
	fmt.Fprint(out, b.String())
	if len(diff) == 0 {
		ok("入口一致：%d 处都指向 %s", len(rows), selfVersionLine())
		return
	}
	warn("入口版本不一致（本进程 %s；%s）→ mnemo setup --force-hook 把钩子/MCP 指回安装位 %s，并确认那里的二进制是新构建",
		selfVersionLine(), strings.Join(diff, " · "), resolveInstallBin(home))
}

// checkSchemaDrift schema.sql 声明、但库里缺失的对象（表/视图/索引/触发器）。
//
// 为什么单独一条（2026-11-26 的事故）：迁移链只升级**已有**对象，从不补 schema.sql 后来
// 新增的对象。`session_vectors` 就是这样在真库里消失的，而 tier=pro 的英文召回完全依赖它
// —— en-80 从 43/51/54 掉到 7/14/20（比 base 还差），doctor 却报 0 问题。
// 报出来就一行命令能修（mnemo db repair），不报就是“看起来一切正常”。
func checkSchemaDrift(out io.Writer, warn func(string, ...any), db *store.DB) {
	miss, err := db.MissingObjects()
	if err != nil {
		// 连 schema 比对都跑不了 —— 库可能损坏，这本身就要报
		warn("schema 漂移检查失败（%v）→ mnemo db repair --dry 看一下", err)
		return
	}
	if len(miss) == 0 {
		return
	}
	names := make([]string, 0, len(miss))
	for i, o := range miss {
		if i >= 6 {
			names = append(names, fmt.Sprintf("…共 %d 个", len(miss)))
			break
		}
		names = append(names, o.Type+" "+o.Name)
	}
	warn("库缺 schema.sql 声明的 %d 个对象（%s）—— 依赖它们的功能会静默失效 → mnemo db repair",
		len(miss), strings.Join(names, ", "))
	_ = out
}

// newestCardAt 最近一次建卡时间（doctor 判断"卡是否过期"用；没有卡返回 0）。
func newestCardAt(db *store.DB, total int) int64 {
	if total == 0 {
		return 0
	}
	var at int64
	_ = db.R().QueryRow(`SELECT COALESCE(MAX(built_at),0) FROM cards`).Scan(&at)
	return at
}

// checkSessionTree 父子边覆盖 + 每个源的库增重。
//
// 为什么这两件事必须一起报（2026-12-06）：把 wf 的 405 个会话收进来之后，"库重了多少、
// 有多少会话挂得上父边"才是判断这一步值不值的依据；只写"源 wf 已启用"等于什么都没说。
func checkSessionTree(out io.Writer, warn func(string, ...any), ok func(string, ...any), db *store.DB) {
	withParent, resolvable, total, err := db.ParentCoverage()
	if err == nil && total > 0 {
		switch {
		case withParent == 0:
			// 只解释"为什么可能没有"不够（2026-12-08 审查 C3）：v22 加 parent_id 不重置游标，
			// 存量库必须先重读头行才补得上，升级的人从体检里得拿到那条命令。
			fmt.Fprintln(out, "· 父子边：0 条（父会话是在 dashboard/subagent 里起的才会有）→ 存量库升级后要回填：`mnemo index --source <源> --reread-headers`（只读头行、幂等）")
		case resolvable < withParent:
			warn("父子边 %d 条，其中 %d 条解析不到父会话（父 id 写错了？沿链证据会接到不存在的会话）",
				withParent, withParent-resolvable)
		default:
			ok("父子边：%d/%d 个会话有父（%d 条边全部能解析）",
				withParent, total, resolvable)
		}
	}
	// 非内置源的体量（内置三个按源码固定，不用报）
	srcs, err := db.SourcesAll()
	if err != nil {
		return
	}
	for _, s := range srcs {
		if s.ID == "pi" || s.ID == "claude" || s.ID == "codex" {
			continue
		}
		n, events, bytes, err := db.SourceIngestStats(s.ID)
		if err != nil || n == 0 {
			continue
		}
		wp, _, _ := db.ParentCoverageOf(s.ID)
		pct := 0
		if n > 0 {
			pct = wp * 100 / n
		}
		fmt.Fprintf(out, "· 源 %s：%d 会话 · %d 事件 · 文本 %.1f MB · 父边覆盖 %d%%（%s）\n",
			s.ID, n, events, float64(bytes)/(1<<20), pct, oneLine(s.Root, 48))
	}
}

// checkWeeklyRun 周回归自检留痕（`trend/weekly.jsonl` 最后一行）。
//
// 为什么要它（2026-12-07）：历史上"plist 没装 + 脚本引用已删文件"造成双重静默停摆，
// trend 几个月没长而没人发现。周任务现在每轮写一行 {at, ok, sets, injects, snapshot}，
// doctor 读最后一行：超过 8 天没成功、或上次直接失败，就在这里报出来。
func checkWeeklyRun(out io.Writer, warn func(string, ...any), ok func(string, ...any)) {
	path := filepath.Join(dataRoot(), "trend", "weekly.jsonl")
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(out, "· 周任务：没有留痕（%s 不存在）→ 先跑一次 mnemo-weekly.sh（或 --dry 看会做什么）\n", path)
		return
	}
	defer f.Close()
	// 只读最后一行：文件很小（每周一行），但用 Seek 从尾部读也就不怕它长
	if fi, err := f.Stat(); err == nil && fi.Size() > 64<<10 {
		_, _ = f.Seek(fi.Size()-64<<10, io.SeekStart)
	}
	var last string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 8<<10), 64<<10)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) != "" {
			last = sc.Text()
		}
	}
	if last == "" {
		fmt.Fprintf(out, "· 周任务：留痕文件是空的（%s）\n", path)
		return
	}
	var rec struct {
		At       int64  `json:"at"`
		OK       bool   `json:"ok"`
		Sets     int    `json:"sets"`
		Injects  int    `json:"injects"`
		Snapshot string `json:"snapshot"`
	}
	if json.Unmarshal([]byte(last), &rec) != nil || rec.At <= 0 {
		fmt.Fprintf(out, "· 周任务：留痕读不出来（最后一行不是合法 JSON）→ 看一下 %s\n", path)
		return
	}
	age := time.Since(time.UnixMilli(rec.At))
	switch {
	case !rec.OK:
		warn("周任务上次**失败**（%s 前，%s）：看 /tmp/mnemo-weekly-*.log → 跑一次 bash ~/.pi/agent/local/mnemo-weekly.sh 复现",
			humanAge(age), time.UnixMilli(rec.At).Format("01-02 15:04"))
	case age > 8*24*time.Hour:
		warn("周任务 %s 没成功过了（上次是 %s）：检查 launchd（local.pi.mnemo-weekly）与脚本自检",
			humanAge(age), time.UnixMilli(rec.At).Format("01-02 15:04"))
	default:
		ok("周任务上次成功 %s（召回 %d 套 · 注入 %d 套 · 快照 %s）", humanAge(age),
			rec.Sets, rec.Injects, rec.Snapshot)
	}
}
