package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/domain"
	"github.com/nekoleamo/mnemo/internal/store"
)

// domainCmd 域包管理：ls / show / validate / new / use。
//
// 为什么要有 new：这是"别人换域"的最低门槛 —— 复制内置包 + 写注释，
// 比让人从零读文档写 YAML 现实得多（文档里的失败模式第一条就是"换域后没人量"）。
func domainCmd() *cobra.Command {
	var dbPath string
	c := &cobra.Command{
		Use:   "domain",
		Short: "域包：语言/域相关的词表与类型学（ls / show / validate / new / use）",
		Long: `域包把"换语言/换域要改的东西"从代码里拿出来：
结论标记词、反信号、代词表、kind 类型学、needle 模板、文档扩展名、合成问门槛。

查找顺序（后者覆盖前者，同名会打 warning）：
  1. 内置（go:embed）               zh-coding / en-coding
  2. 仓库内 domains/                项目自带域
  3. 用户目录 ${MNEMO_HOME}/domains  私有域（默认 ~/.mnemo/domains）
选择器：--domain > MNEMO_DOMAIN > meta.domain > 默认 zh-coding

细节与取舍见 docs/通用算法.md §5。`,
	}
	c.PersistentFlags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.AddCommand(domainLsCmd(&dbPath), domainShowCmd(&dbPath), domainValidateCmd(),
		domainNewCmd(), domainUseCmd(&dbPath))
	return c
}

func domainLsCmd(dbPath *string) *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "ls",
		Short: "列出所有可用域包（含实际加载路径与是否内置）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, _ := store.Open(*dbPath)
			active := ""
			if db != nil {
				defer db.Close()
				active = domain.Resolve("", metaOr(db, "domain"))
			} else {
				active = domain.Resolve("", "")
			}
			type row struct {
				Name      string `json:"name"`
				Active    bool   `json:"active"`
				Builtin   bool   `json:"builtin"`
				Language  string `json:"language,omitempty"`
				Markers   int    `json:"markers"`
				Path      string `json:"path"`
				Desc      string `json:"description,omitempty"`
				LoadError string `json:"load_error,omitempty"`
			}
			var rows []row
			for _, name := range domain.Names() {
				r := row{Name: name, Active: name == active}
				p, err := domain.Load(name)
				if err != nil {
					r.LoadError = err.Error()
				} else {
					r.Builtin = p.Builtin
					r.Language = p.Language
					r.Markers = len(p.Extract.Markers)
					r.Path = p.Path
					r.Desc = p.Description
				}
				rows = append(rows, r)
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(jsonSlice(rows))
			}
			fmt.Fprintf(out, "当前生效：%s\n\n", active)
			for _, r := range rows {
				mark := " "
				if r.Active {
					mark = "*"
				}
				src := "外部"
				if r.Builtin {
					src = "内置"
				}
				if r.LoadError != "" {
					fmt.Fprintf(out, "%s %-12s %s  载入失败：%s\n", mark, r.Name, src, r.LoadError)
					continue
				}
				fmt.Fprintf(out, "%s %-12s %s  %s  %d 组标记  %s\n", mark, r.Name, src,
					nz(r.Language, "-"), r.Markers, r.Path)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

func domainShowCmd(dbPath *string) *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "show [name]",
		Short: "看某个域包的解析结果与实际路径（排查“我改了怎么没生效”）",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			db, _ := store.Open(*dbPath)
			meta := ""
			if db != nil {
				defer db.Close()
				meta = metaOr(db, "domain")
			}
			name = domain.Resolve(name, meta)
			p, err := domain.Load(name)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				// 空结果必须是 [] 而不是 null：kinds / markers / marker.words 都没有 omitempty，
				// 自定义包缺这些字段时 nil 切片会直接变 null。
				p.Extract.Kinds = jsonSlice(p.Extract.Kinds)
				ms := make([]domain.Marker, len(p.Extract.Markers))
				copy(ms, p.Extract.Markers)
				for i := range ms {
					ms[i].Words = jsonSlice(ms[i].Words)
				}
				p.Extract.Markers = ms
				return enc.Encode(p)
			}
			// 打印**实际加载路径**：这行能省掉 80% 的"我改了怎么没生效"排查
			fmt.Fprintf(out, "名称：%s（%s）\n", p.Name, map[bool]string{true: "内置", false: "外部"}[p.Builtin])
			fmt.Fprintf(out, "路径：%s\n", p.Path)
			if p.Extends != "" {
				fmt.Fprintf(out, "继承：%s\n", p.Extends)
			}
			fmt.Fprintf(out, "语言：%s\n", nz(p.Language, "-"))
			fmt.Fprintf(out, "kind：%s\n", strings.Join(p.Extract.Kinds, " / "))
			fmt.Fprintf(out, "结论标记（%d 组）：\n", len(p.Extract.Markers))
			for _, m := range p.Extract.Markers {
				fmt.Fprintf(out, "  %.1f %-11s %s\n", m.Weight, m.Kind, strings.Join(m.Words, "、"))
			}
			fmt.Fprintf(out, "反信号（%d）：%s\n", len(p.Extract.Negatives), strings.Join(p.Extract.Negatives, "、"))
			fmt.Fprintf(out, "代词（%d）：%s\n", len(p.Extract.Pronouns), strings.Join(p.Extract.Pronouns, "、"))
			if len(p.Needles.Templates) > 0 {
				fmt.Fprintf(out, "needle 模板：%s\n", strings.Join(p.Needles.Templates, " / "))
			}
			fmt.Fprintf(out, "文档扩展名（%d）\n", len(p.Docs.Extensions))
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "JSON 输出")
	return c
}

func domainValidateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate <file.yaml>",
		Short: "校验一个域包文件（apiVersion / kind / 重复词 / 大小）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := args[0]
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if len(raw) > domain.MaxPackBytes {
				return fmt.Errorf("%s 超过 %d 字节（域包是词表，不是语料）", path, domain.MaxPackBytes)
			}
			p, err := domain.Parse(raw, path)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s 合法（%s，%d 组标记）\n", path, p.Name, len(p.Extract.Markers))
			return nil
		},
	}
}

func domainNewCmd() *cobra.Command {
	var from, dir string
	c := &cobra.Command{
		Use:   "new <name>",
		Short: "脚手架：从内置包复制一份可编辑的域包",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, _ []string) error {
			name := args0(cmd)
			if strings.ContainsAny(name, `/\`) {
				return fmt.Errorf("包名不能含路径分隔符：%q", name)
			}
			src, err := domain.Load(from)
			if err != nil {
				return err
			}
			target := dir
			if target == "" {
				target = filepath.Join(domain.HomeDir(), "domains")
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			path := filepath.Join(target, name+".yaml")
			if _, err := os.Stat(path); err == nil {
				return fmt.Errorf("%s 已存在（不覆盖；先删或换名字）", path)
			}
			body := scaffold(name, src)
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				return err
			}
			p, err := domain.Parse([]byte(body), path)
			if err != nil {
				return fmt.Errorf("脚手架生成的文件不合法（这是 bug）：%w", err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "已创建 %s（继承 %s，%d 组标记）\n", path, from, len(p.Extract.Markers))
			fmt.Fprintf(out, "下一步：\n  1. 改词表（每加一个词都要能说出\"它为什么属于这个 kind\"）\n")
			fmt.Fprintf(out, "  2. mnemo domain validate %s\n", path)
			fmt.Fprintf(out, "  3. mnemo domain use %s && mnemo note propose --dry\n", name)
			return nil
		},
	}
	c.Flags().StringVar(&from, "from", "zh-coding", "从哪个内置包复制")
	c.Flags().StringVar(&dir, "dir", "", "写到哪个目录（默认 ${MNEMO_HOME}/domains）")
	return c
}

func domainUseCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "use <name>",
		Short: "持久选择域包（写 meta.domain；删掉即回滚到默认）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, _ []string) error {
			name := args0(cmd)
			if _, err := domain.Load(name); err != nil {
				return err
			}
			db, err := store.Open(*dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := db.MetaSet("domain", name); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "域包：%s（写进 meta.domain；换回默认：mnemo domain use zh-coding）\n", name)
			return nil
		},
	}
}

// scaffold 生成带注释的初始包（继承 from，只写差异）。
func scaffold(name string, src *domain.Pack) string {
	var b strings.Builder
	fmt.Fprintf(&b, `# 域包：%s（由 mnemo domain new 生成，继承 %s）
#
# 怎么用：
#   mnemo domain validate <本文件>
#   mnemo domain use %s
#   mnemo note propose --dry          # 看它从你的语料里抽出什么
#
# 三条纪律（见 docs/通用算法.md §5）：
#   1. 每个词都要能说出"它为什么属于这个 kind" —— 说不出来就别加
#   2. 同一个词只能属于一个 kind（validate 会报错）
#   3. 换词表会改变抽取结果，换完要重量接受率与召回（§36 口径）
name: %s
apiVersion: 1
description: 我的域（继承 %s）
extends: %s

extract:
  # 在这里补域特有标记词；父包的词会自动继承（追加，不替换）
  markers: []
  negatives: []
  pronouns: []
  # 父包的 kind 已继承；需要新 kind 时在这里加（并确认它真的是新类型）
  kinds: [%s]

needles:
  templates: [%s]

docs:
  extensions: [%s]

synth:
  minTokens: %d
  minWords: %d
`, name, src.Name, name, name, src.Name, src.Name,
		strings.Join(src.Extract.Kinds, ", "),
		strings.Join(src.Needles.Templates, ", "),
		strings.Join(src.Docs.Extensions, ", "),
		max(1, src.Synth.MinTokens), max(1, src.Synth.MinWords))
	return b.String()
}

func metaOr(db *store.DB, key string) string {
	if db == nil {
		return ""
	}
	v, _ := db.MetaGet(key)
	return v
}

func args0(cmd *cobra.Command) string {
	if a := cmd.Flags().Args(); len(a) > 0 {
		return a[0]
	}
	return ""
}

func nz(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
