package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/detect"
	"github.com/nekoleamo/mnemo/internal/maint"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// setupCmd 一条命令到底：探测 harness → 登记源 → 首索引 → 写 MCP 配置 → 打印体检结论。
//
// 为什么必须有它：零介入的断点不在算法，在**第一次**。文档里"方式 A：MCP（推荐）"要求
// 用户先 init 再 index 再自己拼 MCP 配置，任何一步漏了，后面所有功能都表现为
// "装了但没有任何记忆"，而且不报错。把四步合成一条，是"安装即用"和"说明书正确"
// 之间的差别。
func setupCmd() *cobra.Command {
	var dbPath, tier, embedURL, embedModel, embedKeyEnv string
	var dry, noMCP, noHook, forceHook, asJSON bool
	c := &cobra.Command{
		Use:   "setup",
		Short: "一条命令装好：探测采集源 → 首索引 → 写 MCP 配置 → 体检",
		Long: `零介入安装：探测本机 harness（目前 pi / Claude Code）→ 登记采集源 → 首索引 →
把 mnemo 写进各 harness 的 MCP 配置（幂等，改前备份 .mnemo.bak）→ 打印体检结论。

只做一次性的"起步"工作；之后保鲜由 inject / mcp 顺带触发（零常驻）。
重的部分（页/向量/LSA）不在首轮做，留给你真的要看的时候手动跑。

  mnemo setup                                      # 全自动，base 档（召回零模型）
  mnemo setup --dry                                # 只打印会做什么
  mnemo setup --no-mcp                             # 不碰任何 harness 配置文件
  mnemo setup --tier pro --embed-url http://127.0.0.1:18201 --embed-model Qwen3-Embedding-0.6B
                                                   # 切 pro：同时登记 embedding 目标
                                                   # （切完后 mnemo vector build 建一次向量，
                                                   #  之后维护会自动增量，不再需要人管）`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			rep := setupReport{DB: dbPath}
			tx := out
			if asJSON {
				tx = io.Discard
			}
			iw := &warnTee{w: tx, rep: &rep}
			// 索引是一次性重活：与小页缓存一起压峰值 RSS（与 index 命令同一套）
			debug.SetMemoryLimit(64 << 20)
			store.WriteCacheKB = 8192

			if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
				return err
			}
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()

			// 1) 探测 + 登记（幂等：已登记的源不重复写，也不改用户指定的 root）
			before, err := db.SourcesAll()
			if err != nil {
				return err
			}
			have := map[string]bool{}
			for _, s := range before {
				have[s.ID] = true
				rep.Sources = append(rep.Sources, s.ID+"（已登记）")
			}
			var harnesses []detect.Harness
			if !autodetectOff() {
				harnesses = detect.Existing()
			}
			for _, h := range harnesses {
				if have[h.ID] {
					continue
				}
				if dry {
					fmt.Fprintf(tx, "（dry）会登记采集源 %s（%s）\n", h.Label, h.Root)
					rep.Sources = append(rep.Sources, h.ID)
					continue
				}
				if err := db.UpsertSource(store.Source{ID: h.ID, Kind: h.Kind, Root: h.Root}); err != nil {
					return err
				}
				fmt.Fprintf(tx, "登记采集源：%s（%s）\n", h.Label, h.Root)
				rep.Sources = append(rep.Sources, h.ID)
			}
			if len(rep.Sources) == 0 && !autodetectOff() {
				warnf(&rep, tx, "没探测到任何已知 harness 的会话目录。可用 mnemo init --pi-root <目录> / --claude-root <目录> 显式指定。")
			}

			// 2) 首索引（增量语义：重复跑不会重复写）
			if !dry {
				srcs, err := db.SourcesAll()
				if err != nil {
					return err
				}
				for _, s := range srcs {
					if s.Kind != "jsonl" {
						continue
					}
					if !s.Enabled {
						if !asJSON {
							fmt.Fprintf(tx, "  源 %s 已停用，跳过\n", s.ID)
						}
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("源 %s 已停用，跳过", s.ID))
						continue
					}
					st, err := runIndexSource(db, s.ID, s.Root)
					if err != nil {
						fmt.Fprintf(tx, "  源 %s 索引失败：%v（继续）\n", s.ID, err)
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s 索引失败: %v", s.ID, err))
						continue
					}
					fmt.Fprintf(tx, "  源 %s：文件 %d（跳过 %d）会话 %d 事件 %d\n",
						s.ID, st.Files, st.Skipped, st.Sessions, st.Events)
					printBadFiles(tx, st)
					rep.Warnings = append(rep.Warnings, badFileWarnings(s.ID, st)...)
					rep.Indexed += st.Events
				}
				// 模板问：零模型、几百毫秒，是 base 档表达类查询的主力
				if n, err := buildTemplateQueries(db, templateMaxQ, 100000, false, nil); err == nil {
					rep.Templates = int(n.Added)
				}
				_ = maint.MarkDone(db, time.Now(), "setup 首索引")
			}

			// tier + embedding 目标：都只写 meta（不猜地址，也不替你 ping —— 那是 doctor 的活）
			if tier != "" {
				switch tier {
				case "base", "pro":
					if !dry {
						if err := db.MetaSet("tier", tier); err != nil {
							return err
						}
					}
				default:
					return fmt.Errorf("--tier 只能是 base 或 pro（拿到 %q）", tier)
				}
			}
			if !dry {
				if err := applyEmbedFlags(db, embedURL, embedModel, embedKeyEnv); err != nil {
					return err
				}
			}
			embedNote := setupEmbedNote(db, dry)
			rep.Warnings = append(rep.Warnings, embedNoteWarnings(embedNote)...)

			// 3) MCP 配置（幂等合并 + 备份）
			//
			// 写进去的 command 必须是**安装位**，不是本进程路径（2026-12-06）：仓库里的 dev 构建
			// 跑一次 setup 就把自己的路径钉进真机配置，仓库一挪/一删记忆链路全断 —— MCP 至今
			// 指 v0.4.4 正是当年这么写下的。开发期要换构建：export MNEMO_BIN=<仓库>/bin/mnemo。
			home, herr := os.UserHomeDir()
			if herr != nil {
				// 家目录读不到时后面的钩子/技能/安装位全都会写到错地方，不能当没事：
				// 以前这里是 `home, _ :=`，守卫被丢掉了（2026-12-08 审查）。
				warnf(&rep, tx, "读不到家目录（%v）：钩子/技能/安装位的路径可能不对，建议显式给 MNEMO_HOME 后重跑", herr)
			}
			exe := resolveInstallBin(home)
			switch self, err := os.Executable(); {
			case !installBinResolved(home):
				// 一个安装位都没有 → 只能写当前进程。这多半是仓库里的 dev 构建，
				// 写进真机配置就是"仓库一挪，记忆链路当轮全断"（2026-12-06 实测过）。
				// 但调用方**显式指定**安装位时要跳过这条：`install.sh` 就是
				// `MNEMO_SETUP_BIN=$PREFIX/mnemo $PREFIX/mnemo setup`，此时 self == exe 是预期
				// （2026-12-09 实测：v0.5.5 安装时每次都会打这条假警告）。
				warnf(&rep, tx, "找不到安装位（PATH 与 %s/.local/bin 都没有 mnemo），MCP 配置与钩子会指向当前进程 %s；在用开发构建时请显式指定：MNEMO_SETUP_BIN=<安装位> mnemo setup（或先把 mnemo 装进 PATH）", home, exe)
			case err == nil && self != "" && !sameFile(self, exe):
				fmt.Fprintf(tx, "入口：MCP 配置与钩子写安装位 %s（当前进程 %s 是开发构建，不进真机链路）\n", exe, self)
			}
			if noMCP {
				fmt.Fprintln(tx, "跳过 MCP 配置（--no-mcp）")
			} else {
				for _, p := range registry() {
					res := mergeMCPConfig(p, exe, dbPath, dry)
					switch {
					case res.Err != nil:
						warnf(&rep, tx, "MCP 配置 %s 未改：%v", p.Path, res.Err)
					case res.Changed:
						if dry {
							fmt.Fprintf(tx, "（dry）会向 %s 写入 mnemo 条目\n", p.Path)
							break
						}
						fmt.Fprintf(tx, "MCP 配置 %s：写入 mnemo（备份 %s）\n", p.Path, res.Backup)
						rep.MCP = append(rep.MCP, p.Path)
					default:
						fmt.Fprintf(tx, "MCP 配置 %s：%s\n", p.Path, res.Note)
					}
				}
			}

			// 3.5) 注入钩子（pi）：“不叫也会来”的形态，必须随二进制走而不是手工搬
			if noHook {
				fmt.Fprintln(tx, "跳过注入钩子（--no-hook）")
			} else {
				if err := installInjectHook(iw, home, dbPath, dry, forceHook); err != nil {
					warnf(&rep, tx, "注入钩子未安装：%v", err)
				}
				// 3.6) Claude Code 的钩子：那一边没有 extensions 目录，只有 settings.json 里的
				//      hooks（shell 命令 + stdin JSON）。早先那套系统退役后这里一直是空的 ——
				//      也就是“在 Claude Code 里记忆不会自动来”。
				if err := installClaudeHook(iw, home, dbPath, exe, dry); err != nil {
					warnf(&rep, tx, "Claude Code 注入钩子未安装：%v", err)
				}
			}

			// 3.7) 技能：工具描述只说得清“有这个工具”，说不清“什么时候该用”。
			//      早先那套记忆系统靠两个技能补这一块，退役时一起删了 —— 现在随二进制发布。
			//      它与钩子**不是一回事**：`--no-hook` 只该跳过“每轮自动注入”，不该连
			//      “什么时候该查历史”的说明也不装（2026-11-29：技能升级因此跑不动）。
			if err := installSkill(iw, home, dry, forceHook); err != nil {
				warnf(&rep, tx, "mnemo 技能未安装：%v", err)
			}

			// 4) 体检结论（与 doctor 口径一致：数一遍库里的东西）
			counts, err := db.CountsNow()
			if err != nil {
				return err
			}
			rep.Sessions, rep.Events, rep.Notes = int(counts.Sessions), int(counts.Events), int(counts.Notes)
			fmt.Fprintf(tx, "\n库：%s（schema v%d，tier=%s）\n", db.Path(), store.SchemaVersion, tierOf(db))
			fmt.Fprintf(tx, "会话 %d · 事件 %d · 笔记 %d · 模板问 %d\n", rep.Sessions, rep.Events, rep.Notes, rep.Templates)
			if rep.Sessions == 0 {
				warnf(&rep, tx, "还是没有会话：确认 harness 的会话目录存在，或用 mnemo init --pi-root 指过去。")
			}
			fmt.Fprintln(tx, "下一步：")
			fmt.Fprintln(tx, "  mnemo inject \"你的问题\"   # 手动看一眼召回")
			fmt.Fprintln(tx, "  ⤷ 每轮自动注入：pi 的钩子由本命令安装（--no-hook 可跳过；doctor 会检查版本）")
			fmt.Fprintln(tx, "  ⤷ 其它 harness 用 MCP 工具 mnemo(mode=recall) 主动查")
			if embedNote != "" {
				fmt.Fprint(tx, embedNote)
			}
			if asJSON {
				iw.Flush()
				return json.NewEncoder(out).Encode(rep)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&tier, "tier", "", "档位：base（默认，召回零模型）/ pro（允许调模型）")
	f.StringVar(&embedURL, "embed-url", "", "pro 档 embedding 地址（本地 http://127.0.0.1:18201 或线上 OpenAI 兼容）")
	f.StringVar(&embedModel, "embed-model", "", "pro 档 embedding 模型名（如 Qwen3-Embedding-0.6B / -4B）")
	f.StringVar(&embedKeyEnv, "embed-key-env", "", "线上服务用的 key 放在哪个环境变量（默认 MNEMO_EMBED_KEY；key 本身永不入库）")
	f.BoolVar(&dry, "dry", false, "只看会做什么，不写库也不改配置")
	f.BoolVar(&noMCP, "no-mcp", false, "不碰任何 harness 的 MCP 配置文件")
	f.BoolVar(&noHook, "no-hook", false, "不安装 pi 的注入钩子")
	f.BoolVar(&forceHook, "force-hook", false, "覆盖已存在的注入钩子（含手工旧版）")
	f.BoolVar(&asJSON, "json", false, "JSON 输出（脚本用）")
	return c
}

// setupEmbedNote pro 档的"现在用的是谁、还差什么"。
//
// 为什么需要（2026-11-28）：`setup --tier pro` 以前只写一行 meta 就结束，而 pro 档真正依赖的
// embedding 目标一个字都没提。默认值确实存在（本机 127.0.0.1:18201 + Qwen3-Embedding-0.6B），
// 但**默认不等于在跑**：本机没这个服务时召回会静默退化成 base，用户以为自己在用语义能力。
func setupEmbedNote(db *store.DB, dry bool) string {
	if !capUsable(db, "vector-embed") {
		return ""
	}
	cfg := retrieve.ResolveEmbed(db)
	kind := "本地"
	if cfg.Remote() {
		kind = "线上"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nembedding：%s %s · %s", kind, cfg.URL, cfg.Model)
	if !cfg.Configured() {
		b.WriteString("（未配置 · 无默认值）")
	}
	b.WriteString("\n")
	if !cfg.Configured() {
		b.WriteString("  ⚠ 还没配（没有内置默认值）—— 不配就不会有向量路：\n")
		b.WriteString("    mnemo model set embed_url http://127.0.0.1:18201   # 本地 llama.cpp / TEI / 任意 OpenAI 兼容\n")
		b.WriteString("    mnemo model set embed_model <模型名>                # 必须与服务实际加载的一致\n")
	}
	if cfg.Remote() && cfg.Configured() {
		if cfg.Key == "" {
			fmt.Fprintf(&b, "  ⚠ key **未设置**：线上服务会 401 → export %s=…（key 永不入库）\n", cfg.KeyEnv)
		} else {
			b.WriteString("  key 已设置\n")
		}
	}
	if n, _, err := db.VectorCoverage(); err == nil && n == 0 && !dry {
		b.WriteString("下一步：mnemo vector build   # 建一次会话向量（之后维护每轮自动补 30 个会话）\n")
	}
	b.WriteString("提示：mnemo doctor 会 ping 一次 embedding 服务，确认“档位说好的能力真能用上”\n")
	return b.String()
}

// warnf 把一条告警同时写给人看（⚠ 前缀）并记入 rep.Warnings（--json 的 warnings 字段）。
// 多行提示要自己拼成一条再传——别指望从输出流里猜续行（会把进度行误并进告警）。
func warnf(rep *setupReport, tx io.Writer, format string, args ...any) {
	msg := strings.TrimSpace(fmt.Sprintf(format, args...))
	if rep != nil {
		rep.Warnings = append(rep.Warnings, msg)
	}
	if tx != nil {
		_, _ = fmt.Fprintf(tx, "⚠ %s\n", msg)
	}
}

// embedNoteWarnings 从 setupEmbedNote 的说明文本里抽出以 ⚠ 开头的块（连同缩进续行）作为 warnings。
func embedNoteWarnings(note string) []string {
	var out []string
	lines := strings.Split(note, "\n")
	for i := 0; i < len(lines); i++ {
		s := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(s, "⚠") {
			continue
		}
		parts := []string{strings.TrimSpace(strings.TrimPrefix(s, "⚠"))}
		lead := len(lines[i]) - len(strings.TrimLeft(lines[i], " \t"))
		for j := i + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == "" {
				break
			}
			jl := len(lines[j]) - len(strings.TrimLeft(lines[j], " \t"))
			if jl <= lead { // 续行必须严格更深缩进（同级缩进是另一行提示，不是续行）
				break
			}
			parts = append(parts, strings.TrimSpace(lines[j]))
		}
		out = append(out, strings.Join(parts, " "))
	}
	return out
}

// warnTee 把以 ⚠ 开头的整行收进 rep.Warnings，其余原样透传。
// --json 时底层是 io.Discard：告警不能跟着被吞——文档让 agent 用 warnings 字段判 setup 成败。
// 只做整行捕获，不猜续行（普通进度行也带缩进，误并会把 warnings 弄脏）。
type warnTee struct {
	w   io.Writer
	rep *setupReport
	buf string
}

func (t *warnTee) capture(line string) {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "⚠") {
		t.rep.Warnings = append(t.rep.Warnings, strings.TrimSpace(strings.TrimPrefix(s, "⚠")))
	}
}

func (t *warnTee) Write(p []byte) (int, error) {
	t.buf += string(p)
	for {
		i := strings.IndexByte(t.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(t.buf[:i], "\r")
		t.buf = t.buf[i+1:]
		t.capture(line)
	}
	if t.w != nil {
		_, _ = t.w.Write(p)
	}
	return len(p), nil
}

// Flush 处理末尾没有换行的残余缓冲；编码 JSON 前调用，避免最后一条告警被丢。
func (t *warnTee) Flush() {
	if t.buf != "" {
		t.capture(t.buf)
		t.buf = ""
	}
}

// setupReport setup 的结构化结果（--json）。
type setupReport struct {
	DB        string   `json:"db"`
	Sources   []string `json:"sources"`
	Indexed   int      `json:"indexed_events"`
	Templates int      `json:"templates"`
	Sessions  int      `json:"sessions"`
	Events    int      `json:"events"`
	Notes     int      `json:"notes"`
	MCP       []string `json:"mcp_written,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
}
