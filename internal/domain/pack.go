// Package domain 域包：把"语言/域相关的数据"（词表、类型学、模板、扩展名、阈值）
// 从代码里拿出来，同时**不**把算法也拿出来。
//
// 为什么这么切（docs/通用算法.md §5）：
//   - 算法策略（切分函数、payload 试探解析）留代码 —— 外置会失去单二进制/可测试性/安全边界
//   - 词表与类型学外置 —— 换域的人最常见、也最需要改的就是这两类
//
// 五级优先级（后者覆盖前者；同名覆盖打 warning 而不是静默）：
//
//  1. 内置（go:embed）
//  2. 仓库内 domains/（$PWD/domains/*.yaml，项目自带域）
//  3. 用户目录 ${MNEMO_HOME}/domains/*.yaml（私有域）
//  4. 选择器：meta.domain（持久）> MNEMO_DOMAIN（临时）
//  5. 单命令 --domain（只在调试/对比时用）
//
// 为什么选择器与包内容分开存：meta 里存包内容是"不可 diff、不可 PR、不可 code review"的
// 反模式（§5.2 判 D）。meta 只记"选了哪个包"，包本身是文件。
package domain

import (
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// APIVersion 当前支持的包格式版本。不认的版本直接报错，不猜。
const APIVersion = 1

// DefaultName 默认包名（内置）。
//
// 单独一个常量：用 Resolve("", "") 判"是不是默认包"是错的 —— 环境变量会参与解析，
// 结果"设了 MNEMO_DOMAIN 之后，任何包都被当成默认包"（体检就不会提示没有评测集）。
const DefaultName = "zh-coding"

// MaxPackBytes 单个包的上限（词表是数据，不是仓库；超过说明塞了语料进来）。
const MaxPackBytes = 256 << 10

//go:embed builtin/*.yaml
var builtinFS embed.FS

// Pack 一个域包。
type Pack struct {
	APIVersion  int     `yaml:"apiVersion" json:"apiVersion"`
	Name        string  `yaml:"name" json:"name"`
	Description string  `yaml:"description,omitempty" json:"description,omitempty"`
	Language    string  `yaml:"language,omitempty" json:"language,omitempty"`
	Extends     string  `yaml:"extends,omitempty" json:"extends,omitempty"`
	Extract     Extract `yaml:"extract" json:"extract"`
	Needles     Needles `yaml:"needles,omitempty" json:"needles,omitempty"`
	Docs        Docs    `yaml:"docs,omitempty" json:"docs,omitempty"`
	Synth       Synth   `yaml:"synth,omitempty" json:"synth,omitempty"`

	// Path 实际加载的文件路径（内置包是 "<builtin>/xxx.yaml"）。
	//
	// 为什么要暴露它：`domain show` 打印这一行能省掉 80% 的"我改了怎么没生效"排查。
	Path string `yaml:"-" json:"path"`
	// Builtin 是否来自内置包（内置包不允许被同名文件静默覆盖而不提示）。
	Builtin bool `yaml:"-" json:"builtin"`
}

// Extract 结论抽取用的词表与类型学。
type Extract struct {
	Markers   []Marker `yaml:"markers" json:"markers"`
	Negatives []string `yaml:"negatives,omitempty" json:"negatives,omitempty"`
	Pronouns  []string `yaml:"pronouns,omitempty" json:"pronouns,omitempty"`
	Kinds     []string `yaml:"kinds" json:"kinds"`
}

// Marker 一条标记规则（权重越高越像"该记下来的结论"）。
type Marker struct {
	Weight float64  `yaml:"weight" json:"weight"`
	Kind   string   `yaml:"kind" json:"kind"`
	Words  []string `yaml:"words" json:"words"`
}

// Needles 评测集 needle 模板（P1-5 用）。
type Needles struct {
	Templates []string `yaml:"templates,omitempty" json:"templates,omitempty"`
}

// Docs 文档层收录的扩展名（P2 用）。
type Docs struct {
	Extensions []string `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

// Synth 合成问门槛（替换原来写死的"≥6 汉字或 ≥2 英文词"）。
type Synth struct {
	MinTokens int `yaml:"minTokens,omitempty" json:"minTokens,omitempty"`
	MinWords  int `yaml:"minWords,omitempty" json:"minWords,omitempty"`
}

// SearchDirs 外部包目录（靠前的优先）。
//
// $PWD/domains 写在前面：cd 到项目里就跑项目自带的域，与 .editorconfig 同一套直觉。
func SearchDirs() []string {
	var dirs []string
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, filepath.Join(wd, "domains"))
	}
	dirs = append(dirs, filepath.Join(HomeDir(), "domains"))
	return dirs
}

// HomeDir 数据目录（默认 ~/.mnemo，与 store/dual 的约定一致）。
func HomeDir() string {
	if v := strings.TrimSpace(os.Getenv("MNEMO_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mnemo"
	}
	return filepath.Join(home, ".mnemo")
}

// Names 所有可用的包名（内置 + 外部目录；同名去重，外部优先）。
func Names() []string {
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, d := range SearchDirs() {
		for _, n := range namesIn(d) {
			add(n)
		}
	}
	entries, _ := builtinFS.ReadDir("builtin")
	for _, e := range entries {
		add(strings.TrimSuffix(e.Name(), ".yaml"))
	}
	sort.Strings(out)
	return out
}

func namesIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml") {
			out = append(out, strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".yaml"), ".yml"))
		}
	}
	return out
}

// Load 按名字加载包（叠加 extends），返回解析后的包与实际路径。
func Load(name string) (*Pack, error) {
	if strings.TrimSpace(name) == "" {
		name = DefaultName
	}
	seen := map[string]bool{}
	p, err := loadRaw(name, seen)
	if err != nil {
		return nil, err
	}
	if err := Validate(p); err != nil {
		return nil, err
	}
	return p, nil
}

// loadRaw 递归加载 + 合并 extends（子包覆盖父包的同名字段）。
func loadRaw(name string, seen map[string]bool) (*Pack, error) {
	if seen[name] {
		return nil, fmt.Errorf("域包 extends 成环：%s", name)
	}
	seen[name] = true
	p, err := readOne(name)
	if err != nil {
		return nil, err
	}
	if p.Extends == "" {
		return p, nil
	}
	parent, err := loadRaw(p.Extends, seen)
	if err != nil {
		return nil, fmt.Errorf("加载父包 %s：%w", p.Extends, err)
	}
	merge(parent, p)
	parent.Path = p.Path
	parent.Builtin = p.Builtin
	parent.Extends = p.Extends
	return parent, nil
}

// merge 子包覆盖父包：标量取子包非零值，切片/词表**追加**（子包补充父包，而不是替换）。
//
// 为什么切片是追加：域包的主用途是"在某语言基础上补几个域特有词"，
// 替换式会逼人复制整个词表（然后就漂移了）。
func merge(dst, src *Pack) {
	if src.Name != "" {
		dst.Name = src.Name
	}
	if src.Description != "" {
		dst.Description = src.Description
	}
	if src.Language != "" {
		dst.Language = src.Language
	}
	dst.Extract.Markers = append(dst.Extract.Markers, src.Extract.Markers...)
	dst.Extract.Negatives = append(dst.Extract.Negatives, src.Extract.Negatives...)
	dst.Extract.Pronouns = append(dst.Extract.Pronouns, src.Extract.Pronouns...)
	dst.Extract.Kinds = dedupe(append(dst.Extract.Kinds, src.Extract.Kinds...))
	dst.Needles.Templates = dedupe(append(dst.Needles.Templates, src.Needles.Templates...))
	dst.Docs.Extensions = dedupe(append(dst.Docs.Extensions, src.Docs.Extensions...))
	if src.Synth.MinTokens > 0 {
		dst.Synth.MinTokens = src.Synth.MinTokens
	}
	if src.Synth.MinWords > 0 {
		dst.Synth.MinWords = src.Synth.MinWords
	}
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// readOne 读单个包文件：外部目录优先，其次内置。
func readOne(name string) (*Pack, error) {
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return nil, fmt.Errorf("包名不能含路径分隔符：%q", name)
	}
	for _, dir := range SearchDirs() {
		for _, ext := range []string{".yaml", ".yml"} {
			path := filepath.Join(dir, name+ext)
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if len(raw) > MaxPackBytes {
				return nil, fmt.Errorf("%s 超过 %d 字节（域包是词表，不是语料）", path, MaxPackBytes)
			}
			var p Pack
			if err := yaml.Unmarshal(raw, &p); err != nil {
				return nil, fmt.Errorf("%s 解析失败：%w", path, err)
			}
			p.Path = path
			return &p, nil
		}
	}
	raw, err := builtinFS.ReadFile("builtin/" + name + ".yaml")
	if err != nil {
		return nil, fmt.Errorf("找不到域包 %q（可用：%s）", name, strings.Join(Names(), ", "))
	}
	var p Pack
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("内置包 %s 解析失败：%w", name, err)
	}
	p.Path = "<builtin>/" + name + ".yaml"
	p.Builtin = true
	return &p, nil
}

// Validate 校验包（外置文件的必要条件）。
func Validate(p *Pack) error {
	var errs []string
	if p == nil {
		return errors.New("域包为空")
	}
	if p.APIVersion != APIVersion {
		errs = append(errs, fmt.Sprintf("apiVersion=%d，本二进制只认 %d（不猜版本）", p.APIVersion, APIVersion))
	}
	if strings.TrimSpace(p.Name) == "" {
		errs = append(errs, "name 不能为空")
	}
	kinds := map[string]bool{}
	for _, k := range p.Extract.Kinds {
		kinds[k] = true
	}
	if len(kinds) == 0 {
		errs = append(errs, "extract.kinds 不能为空（否则 kind 无处校验）")
	}
	seenWord := map[string]string{}
	for i, m := range p.Extract.Markers {
		if len(m.Words) == 0 {
			errs = append(errs, fmt.Sprintf("markers[%d] 没有词", i))
		}
		if m.Kind == "" || !kinds[m.Kind] {
			errs = append(errs, fmt.Sprintf("markers[%d].kind=%q 不在 extract.kinds 里", i, m.Kind))
		}
		if m.Weight <= 0 || m.Weight > 5 {
			errs = append(errs, fmt.Sprintf("markers[%d].weight=%v 越界（0~5）", i, m.Weight))
		}
		for _, w := range m.Words {
			if strings.TrimSpace(w) == "" {
				errs = append(errs, fmt.Sprintf("markers[%d] 含空词", i))
				continue
			}
			// 同一个词进两个 kind = 复制粘贴漂移（§5.8），必须报错
			if prev, ok := seenWord[w]; ok && prev != m.Kind {
				errs = append(errs, fmt.Sprintf("词 %q 同时属于 %s 与 %s", w, prev, m.Kind))
			}
			seenWord[w] = m.Kind
		}
	}
	for _, list := range [][]string{p.Extract.Negatives, p.Extract.Pronouns} {
		for _, w := range list {
			if strings.TrimSpace(w) == "" {
				errs = append(errs, "反信号/代词表含空串")
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("域包 %s 不合法：\n  - %s", p.Name, strings.Join(errs, "\n  - "))
	}
	return nil
}

// Resolve 按"选择器 > meta > 默认"决定用哪个包。
//
// 优先级故意让显式参数最高：`--domain` 只用于调试/对比，不该改持久状态。
func Resolve(flagValue, metaValue string) string {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("MNEMO_DOMAIN")); v != "" {
		return v
	}
	if v := strings.TrimSpace(metaValue); v != "" {
		return v
	}
	return DefaultName
}

// Parse 从字节解析并校验一个包（`domain validate` 与测试用）。
//
// 与 Load 的区别：不做 extends 解析（校验单文件时父包可能不在），
// 但**校验规则完全相同** —— 否则会出现"validate 过了、load 挂了"。
func Parse(raw []byte, path string) (*Pack, error) {
	var p Pack
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("%s 解析失败：%w", path, err)
	}
	p.Path = path
	p.Builtin = strings.HasPrefix(path, "<builtin>")
	if err := Validate(&p); err != nil {
		return nil, err
	}
	return &p, nil
}
