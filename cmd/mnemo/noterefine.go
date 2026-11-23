package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// 笔记改写（pro 档离线能力）：把 pending 笔记改写成"自包含的一句话"。
//
// 为什么需要它（实测）：零模型抽出来的是**原文句**，脱离上下文就看不懂 ——
// 盲评"能不能当长期笔记"只有 0.08 分；纯 LLM 端到端抽取 0.83 分；
// 而"零模型找候选 + LLM 改写"是 **1.17 分**（最高）。
//
// 原因：零模型擅长"找到那句有价值的话"（原文、不丢事实），
// LLM 擅长"补全主语、去掉指代"（自包含）。两件事分开做比一次做完更好 ——
// 端到端让模型自己挑句子，它会把具体路径/数字抽象掉（0.83 那批的典型失败）。
//
// 定位：**离线**批处理，不进运行时。mnemo 铁律是 base 零模型 / pro 仅 embedding；
// LLM 只做离线改写，产物入库，运行时一秒都不花。
const refinePrompt = `把下面这句改写成一条「自包含的长期笔记」：补全主语/项目/对象，去掉指代和过程词，≤80 字，只输出改写后的句子。

%s`

// runRefineJob 自动改写：导出 pending → 跑配置好的批处理命令 → 回写（保持 pending 等人工裁决）。
//
// 三道前提，缺一不跑（避免"悄悄花钱"）：
//  1. 档位是 pro；2. 能力 note-refine 显式开启；3. 配了 llm_cmd。
//
// 由 `mnemo maintain` 调用 —— 于是改写也变成"保鲜"的一部分，用户不用记两个命令。
func runRefineJob(db *store.DB, dbPath string, out io.Writer) (int, error) {
	if tier.Resolve(db.Tier()) != tier.Pro {
		return 0, nil
	}
	if !modelcfg.Enabled(db, "note-refine") {
		return 0, nil
	}
	tmpl := modelcfg.Get(db, "llm_cmd")
	if tmpl == "" {
		fmt.Fprintln(out, "  笔记改写：已开启但没配 llm_cmd，跳过（mnemo model set llm_cmd …）")
		return 0, nil
	}
	notes, err := db.ListNotes("", "", "pending", 50)
	if err != nil || len(notes) == 0 {
		return 0, err
	}
	dir, err := os.MkdirTemp("", "mnemo-refine-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.jsonl")
	res := filepath.Join(dir, "out.jsonl")
	f, err := os.Create(in)
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(f)
	for _, n := range notes {
		if err := enc.Encode(map[string]any{"id": n.ID, "payload": fmt.Sprintf(refinePrompt, n.Text)}); err != nil {
			f.Close()
			return 0, err
		}
	}
	f.Close()

	bin, args := modelcfg.Run(tmpl, in, res)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...)
	if b, err := c.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("批处理命令失败：%w（输出尾部：%s）", err, tailText(string(b), 200))
	}
	n, err := importRefined(db, res, false)
	if err != nil {
		return n, err
	}
	fmt.Fprintf(out, "  笔记改写：%d 条已改写（仍为 pending，mnemo note review 确认）\n", n)
	return n, nil
}

// importRefined 从批处理输出回写（供命令与自动任务共用）。
func importRefined(db *store.DB, path string, accept bool) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return importRefinedFrom(db, f, accept)
}

// importRefinedFrom 同上，但从 io.Reader 读 —— 界面上的「导入改写结果」是上传的文件，
// 不该为了让 GUI 复用而先落盘到临时目录（多一处要清理的东西）。
func importRefinedFrom(db *store.DB, src io.Reader, accept bool) (int, error) {
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 1<<20), 4<<20)
	updated := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID  int64  `json:"id"`
			Out string `json:"out"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		text := strings.TrimSpace(row.Out)
		if row.ID == 0 || text == "" || len([]rune(text)) > 200 {
			continue
		}
		patch := store.NotePatch{Text: text}
		if accept {
			patch.State = "accepted"
		}
		if ok, err := db.UpdateNote(row.ID, patch); err != nil {
			return updated, err
		} else if ok {
			updated++
		}
	}
	return updated, sc.Err()
}

// tailText 取字符串尾部 N 字节（报错信息里用，避免刷屏）。
func tailText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// noteRefineCmd 两段式：--export 导出待改写，--import 回写改写结果。
func noteRefineCmd() *cobra.Command {
	var dbPath, exportPath, importPath, state string
	var limit int
	var accept bool
	c := &cobra.Command{
		Use:   "refine",
		Short: "用 LLM 把笔记改写成自包含句子（离线两段式；pro 档能力）",
		Long: `两段式改写，**mnemo 自己不发模型请求**：

  1) mnemo note refine --export /tmp/notes.jsonl --state pending --limit 30
     → 每条待改写笔记一行 JSON（含 payload 提示词），交给任意批处理（你的批处理入口）
  2) mnemo note refine --import /tmp/notes.out.jsonl [--accept]
     → 回写改写后的正文（revision+1 保留历史）；--accept 同时把它们转成 accepted

为什么这么做（实测数据，docs/bench-tuning.md §39）：
  零模型直抽 0.08 分（脱离上下文看不懂）· 纯 LLM 端到端 0.83 分 · **候选+改写 1.17 分**
所以候选仍由零模型出（它擅长"找到那句有价值的话"），LLM 只负责"补全主语、去掉指代"。`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := requireTierFor(db, "note-refine"); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			switch {
			case exportPath != "":
				notes, err := db.ListNotes("", "", state, limit)
				if err != nil {
					return err
				}
				if len(notes) == 0 {
					fmt.Fprintf(out, "没有 state=%s 的笔记可改写\n", state)
					return nil
				}
				f, err := os.Create(exportPath)
				if err != nil {
					return err
				}
				defer f.Close()
				bw := bufio.NewWriter(f)
				enc := json.NewEncoder(bw)
				for _, n := range notes {
					if err := enc.Encode(map[string]any{
						"id":      n.ID,
						"payload": fmt.Sprintf(refinePrompt, n.Text),
					}); err != nil {
						return err
					}
				}
				bw.Flush()
				fmt.Fprintf(out, "已导出 %d 条（state=%s）→ %s\n", len(notes), state, exportPath)
				fmt.Fprintln(out, "下一步：your-batch --in 该文件 --field payload --prompt '{text}' --out 结果.jsonl")
				return nil

			case importPath != "":
				n, err := importRefined(db, importPath, accept)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "回写完成：更新 %d 条", n)
				if accept {
					fmt.Fprintf(out, "（已转 accepted）")
				}
				fmt.Fprintln(out)
				return nil
			}
			return fmt.Errorf("要 --export 或 --import 之一")
		},
	}
	f := c.Flags()
	f.StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	f.StringVar(&exportPath, "export", "", "导出待改写笔记到 JSONL")
	f.StringVar(&importPath, "import", "", "回写改写结果 JSONL")
	f.StringVar(&state, "state", "pending", "导出哪些状态的笔记")
	f.IntVar(&limit, "limit", 50, "最多导出几条")
	f.BoolVar(&accept, "accept", false, "回写后直接转 accepted")
	return c
}
