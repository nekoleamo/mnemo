package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/llm"
	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// modelCmd 所有"要用模型的地方"的统一配置与开关。
//
// 这个命令存在的理由：模型相关的东西散在环境变量、meta、档位、能力表四处，
// 用户记不住也看不出"现在到底哪几个开着、在花钱"。所以给一张表 + 三个动作（ls/set/on/off）。
func modelCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "model",
		Short: "模型统一配置：看/设/开关每个用到模型的能力（embedding、离线 LLM）",
		Long: `列出所有"需要模型"的能力、它们的配置项与开关状态。

  mnemo model ls                     # 表格：能力 · 档位 · 开关 · 用到的配置项
  mnemo model set embed_url …        # 设配置（写 meta；环境变量永远优先）
  mnemo model on note-refine         # 开启某能力（写 meta cap_<key>=1）
  mnemo model off note-refine        # 关闭
  mnemo model test vector-embed      # 探活（embedding 会真发一次请求）

两条纪律：key **只存环境变量名**、不写值；需要模型的能力**一律默认关**。`,
	}
	c.PersistentFlags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.AddCommand(modelLsCmd(&dbPath), modelSetCmd(&dbPath), modelToggleCmd(&dbPath, true),
		modelToggleCmd(&dbPath, false), modelTestCmd(&dbPath))
	return c
}

func modelLsCmd(dbPath *string) *cobra.Command {
	var format string
	c := &cobra.Command{
		Use:   "ls",
		Short: "列出所有用模型的能力与配置",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			t := tier.Resolve(db.Tier())
			if format == "json" {
				// GUI/脚本用：与 mnemo config dump 的 capabilities 字段同构
				type capJSON struct {
					Key, Name, Kind                string
					Enabled, Available, NeedsModel bool
					Fields                         []string
					Note                           string
				}
				var caps []capJSON
				for _, mc := range modelcfg.Caps(db) {
					caps = append(caps, capJSON{
						Key: mc.Key, Name: mc.Name, Kind: mc.Kind, Enabled: mc.Enabled,
						Available:  tier.Allows(t, mc.Key),
						NeedsModel: mc.Kind == "model" || mc.Kind == "model-offline",
						Fields:     mc.Fields, Note: mc.Note,
					})
				}
				return json.NewEncoder(out).Encode(map[string]any{
					"tier": t, "capabilities": caps, "config": modelcfg.Fields(db),
				})
			}
			fmt.Fprintf(out, "档位：%s\n\n能力：\n", t)
			for _, c := range modelcfg.Caps(db) {
				state := "关"
				// 写路径（如 mcp-remember）**没有开关也没有配置**：它只看档位。
				// 这里显示 `[关]` 会让人以为 `mnemo model on` 能打开它 —— 那正是本项目
				// 反复要防的"死键"（校准日志说改了、行为一动不动）。
				writePath := len(c.Fields) == 0 && c.Kind == string(tier.ModelOffline)
				switch {
				case writePath:
					state = "—"
				case c.Enabled:
					state = "开"
				}
				gate := ""
				if t != tier.Pro {
					gate = "  ← 当前档位不可用（mnemo init --tier pro）"
				}
				fmt.Fprintf(out, "  [%s] %-16s %s%s\n", state, c.Key, c.Name, gate)
				if writePath {
					fmt.Fprintf(out, "       写路径：没有开关与配置，只看档位（base 档不写）\n")
				} else if len(c.Fields) > 0 {
					fmt.Fprintf(out, "       配置：%s\n", strings.Join(c.Fields, " · "))
				}
			}
			fmt.Fprintln(out, "\n配置项：")
			for _, f := range modelcfg.Fields(db) {
				val := f.Value
				if val == "" {
					val = "（未设）"
				}
				if f.Secret {
					val = "变量名：" + val
				}
				fmt.Fprintf(out, "  %-14s = %s\n", f.Key, val)
				if f.Note != "" {
					fmt.Fprintf(out, "                 %s\n", f.Note)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&format, "format", "text", "输出格式：text|json")
	return c
}

func modelSetCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "set <key> <value>",
		Short: "设一个配置项（写 meta；环境变量优先于它）",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := modelcfg.Set(db, args[0], args[1]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s = %s\n", args[0], args[1])
			if args[0] == "embed_url" || args[0] == "embed_model" {
				fmt.Fprintln(cmd.OutOrStdout(), "提示：换了 embedding 模型/地址后，向量表要整表重建（mnemo vector build）。")
			}
			return nil
		},
	}
}

func modelToggleCmd(dbPath *string, on bool) *cobra.Command {
	use := "off"
	short := "关闭一个用到模型的能力"
	if on {
		use, short = "on", "开启一个用到模型的能力"
	}
	return &cobra.Command{
		Use:   use + " <capability>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			key := args[0]
			if _, ok := tier.Lookup(key); !ok {
				return fmt.Errorf("未知能力 %q（mnemo model ls 看可用列表）", key)
			}
			if on {
				if err := requireTierFor(db, key); err != nil {
					return err
				}
			}
			if err := modelcfg.SetEnabled(db, key, on); err != nil {
				return err
			}
			state := "已关闭"
			if on {
				state = "已开启"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s：%s\n", key, state)
			if on {
				for _, f := range modelcfg.Fields(db) {
					for _, need := range capFieldsOf(key) {
						if f.Key == need && f.Value == "" {
							fmt.Fprintf(cmd.OutOrStdout(), "提示：还缺配置 %s（mnemo model set %s <值>）\n", need, need)
						}
					}
				}
			}
			return nil
		},
	}
}

// modelTestCmd 探活：embedding 真发一次请求；离线 LLM 只检查命令模板配没配。
func modelTestCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "test <capability>",
		Short: "探活（embedding 会真发一次请求）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			key := args[0]
			if err := requireTierFor(db, key); err != nil {
				return err
			}
			// CLI 给 10 s：人在终端里等得起，而且慢不一定代表坏（冷启动、本地模型加载）。
			msg, err := capPing(cmd.Context(), db, key, 10*time.Second)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", msg)
			return nil
		},
	}
}

// capPing 探活一个需要模型的能力：embedding 真发一次请求，离线 LLM 只查命令模板可不可执行。
//
// 为什么抽成函数：命令行与界面（/model 页的「探活」）必须是同一份判断 ——
// "界面上说能连、命令行连不上"这种分叉最难查。差只差超时（CLI 10 s、界面 3 s）。
// 返回的是不带 ✓ 的人话（界面直接把它写进 meta 显示）。
func capPing(ctx context.Context, db *store.DB, key string, timeout time.Duration) (string, error) {
	switch key {
	case "vector-embed", "vector-build":
		cfg := retrieve.ResolveEmbed(db)
		if !cfg.Configured() {
			return "", fmt.Errorf("pro 档还没配 embedding 目标（没有内置默认值）：\n" +
				"  mnemo model set embed_url http://127.0.0.1:18201   # 本地 llama.cpp / TEI / 任意 OpenAI 兼容\n" +
				"  mnemo model set embed_model <模型名>                # 必须与服务实际加载的一致")
		}
		client := vector.New(cfg.URL, cfg.Model, timeout).WithKey(cfg.Key)
		pctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		t0 := time.Now()
		if err := client.Ping(pctx); err != nil {
			return "", fmt.Errorf("连不上 %s（%s）：%w\n本机服务：先确认本地 embedding 已起来；线上：检查 embed_url 与 key 环境变量 %s",
				cfg.URL, cfg.Model, err, cfg.KeyEnv)
		}
		return fmt.Sprintf("embedding 可用：%s · %s（%s）", cfg.URL, cfg.Model,
			time.Since(t0).Round(time.Millisecond)), nil
	case "mcp-remember":
		// 写路径不调模型：探活只确认"档位够 + 有来源会话"，免得把 LLM 通道的问题报成写不进去。
		if tier.Resolve(db.Tier()) != tier.Pro {
			return "", fmt.Errorf("remember 只在 pro 档可用（当前 %s）：base 档承诺纯读取", db.Tier())
		}
		return "写路径可用（pro 档；来源会话由 MCP 环境的 MNEMO_SESSION / PI_SESSION_ID 提供）", nil
	case "note-refine", "synth-generate", "page-llm", "card-refine", "fact-extract", "deep-rerank", "note-contradict", "digest", "rel-extract":
		// 两条通道：llm_cmd（外部批处理，优先）或内置端点（llm_endpoint + llm_model）。
		if tmpl := strings.TrimSpace(modelcfg.Get(db, "llm_cmd")); tmpl != "" {
			bin, rest := modelcfg.Run(tmpl, "IN.jsonl", "OUT.jsonl")
			if _, err := exec.LookPath(bin); err != nil {
				return "", fmt.Errorf("批处理命令的可执行文件找不到：%s（%w）", bin, err)
			}
			return fmt.Sprintf("通道 llm_cmd 可用：%s %s\n  （mnemo 自己不发模型请求：真正的模型调用由这条命令完成）",
				bin, strings.Join(rest, " ")), nil
		}
		cfg := modelcfg.LLMEndpoint(db)
		if !cfg.Configured() {
			// 一行写完：界面把失败信息按**尾部** 200 字符截断存进 meta，
			// 分成三行的话用户看到的是"最后一行命令"，反而不知道缺的是哪条通道。
			return "", fmt.Errorf("还没配 LLM 通道：mnemo model set llm_cmd '<命令> {in} {out}'（外部批处理），" +
				"或 llm_endpoint + llm_model（内置端点，线上再加 llm_key_env / MNEMO_LLM_KEY）")
		}
		if modelcfg.RemoteEndpoint(cfg.URL) && cfg.Key == "" {
			return "", fmt.Errorf("端点通道缺 key：export %s=…（key 只从环境变量读，永不入库）", cfg.KeyEnv)
		}
		client := llm.New(cfg.URL, cfg.Model, cfg.Key, timeout)
		pctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		t0 := time.Now()
		if err := client.Ping(pctx); err != nil {
			return "", fmt.Errorf("端点不可用（%s · %s）：%w", cfg.URL, cfg.Model, err)
		}
		return fmt.Sprintf("通道 endpoint 可用：%s · %s（%s）\n  （只有离线任务与 --deep 会用它，召回主链路永不发请求）",
			cfg.URL, cfg.Model, time.Since(t0).Round(time.Millisecond)), nil
	}
	return "", fmt.Errorf("能力 %q 不需要模型，无需测试", key)
}

func capFieldsOf(key string) []string {
	switch key {
	case "vector-embed", "vector-build":
		return []string{"embed_url", "embed_model", "embed_key_env"}
	case "note-refine", "synth-generate", "page-llm", "card-refine", "fact-extract", "deep-rerank", "note-contradict", "digest", "rel-extract":
		return []string{"llm_cmd", "llm_endpoint", "llm_model", "llm_key_env"}
	case "mcp-remember":
		return nil // 写路径没有可配项（会话 id 来自 MCP 进程环境）
	}
	return nil
}
