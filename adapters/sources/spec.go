// Package sources 是数据驱动的采集适配器：一个 harness ＝ 一份 yaml 声明 + 这里的通用驱动。
//
// 以前新增一个 harness 是「写一个 adapter 包（pi 480 行 / claude 383 行，结构重复约 600 行）+
// initCmd 登记 + runIndexSource 的 switch」三处 Go 改动 + 一次发版；现在只是往
// ~/.mnemo/sources/ 丢一个 yaml（内置 pi / claude / codex 三份）。
//
// 边界（刻意不做的）：yaml 只描述「字段在哪、怎么映射成事件」，不做表达式求值；
// 分支只有「分派键 key → cases」和「parts 类型 → 规则」两层。认不出的格式就报错，不猜。
package sources

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/nekoleamo/mnemo/internal/store"
)

//go:embed pi.yaml
var piYAML string

//go:embed claude.yaml
var claudeYAML string

//go:embed codex.yaml
var codexYAML string

//go:embed dsh.yaml
var dshYAML string

// Spec 一个采集源的声明。
type Spec struct {
	ID      string `yaml:"id"`      // 源 id（sources.id / --source 取值）
	Label   string `yaml:"label"`   // 给人看的名字
	Kind    string `yaml:"kind"`    // 采集方式：目前只有 jsonl
	Harness string `yaml:"harness"` // 写进 sessions.harness（空 = ID）
	Root    string `yaml:"root"`    // 默认根目录（支持 ~ 与 ${VAR:-默认}）
	Env     string `yaml:"env"`     // 覆盖根目录的环境变量
	Suffix  string `yaml:"suffix"`  // 文件名后缀（默认 .jsonl）
	// Exclude 路径里含这些**目录名**的分支整枝跳过（v22）。
	// 为什么需要（2026-12-06 实测）：wf 的会话树里混着 `subagent-artifacts/`（子代理的
	// 输入/输出 JSON 转储，没有会话头），一张 glob 把 251 个垃圾"会话"也收进了库 ——
	// 它们没有 cwd、project 会落成 "subagent-artifacts"，还会稀释覆盖率。
	Exclude []string `yaml:"exclude"`

	// Compression 文件压缩方式（目前只支持 "" 与 "zstd"；zstd 在 adapter.go 里流式解压，
	// 整文件读：压缩流不能按字节偏移续读，游标记成已验证到文件尾，文件变了整份重读（hash 去重兑底））。
	Compression string `yaml:"compression"`

	Session   Session          `yaml:"session"`
	TS        []string         `yaml:"ts"`         // 行时间候选路径（ended_at 用）
	EndedAt   string           `yaml:"ended_at"`   // tail8（pi 的口径）| max（默认）
	OnlyTypes []string         `yaml:"only_types"` // 只处理外层 type 属于这些值的行（空 = 全部）
	Key       []string         `yaml:"key"`        // 分派键候选路径（取第一个非空串）
	Cases     map[string]*Case `yaml:"cases"`      // 分派键取值 → 规则
	// RequireCases case 级 require 子分派：先于 Cases 按声明顺序求值，命中即产出、不再走 key 分派。
	// 同一个分派键要再按布尔/枚举字段分流时只能靠它（claude 的 isCompactSummary 用户行与普通
	// user 行同 key；dsh 的 runtime-context 快照要与真人 user 行分流）。
	RequireCases []RequireCase `yaml:"require_cases"`
	PathKeys     []string      `yaml:"path_keys"` // 从工具入参里抽文件路径的键顺序

	re *regexp.Regexp // filename_id 编译结果
}

// Session 会话元信息：从文件第 0 行取（增量续读会错过它，所以每次只读一行）。
type Session struct {
	Require    map[string]string `yaml:"require"`     // 首行必须满足的字段（不满足则只取 id，project 落回目录）
	ID         []string          `yaml:"id"`          // 会话 id 候选路径
	StartedAt  []string          `yaml:"started_at"`  // 开始时间候选路径
	Cwd        []string          `yaml:"cwd"`         // 工作目录候选路径
	FilenameID string            `yaml:"filename_id"` // id 取不到时从文件名匹配的正则（第 1 捕获组）
	// Parent 父会话候选路径（v22）。pi 写的是**父会话文件的绝对路径**
	// （`…/2026-08-30T13-35-33-919Z_01a052e1-…jsonl`），所以取值后还要用 FilenameID
	// 从 basename 里抠出 uuid；取不到 uuid 就原样当 id 用（有的 harness 直接存 id）。
	// 为什么要有它（2026-12-06）：wf 的子会话全挂在父会话下面，不建这条边，
	// "上一轮规划阶段定了什么"这类跨会话问题永远只能靠时间邻近猜。
	Parent []string `yaml:"parent"`
}

// RequireCase 带条件的整行规则（case 级 require 子分派）。
//
// Require 的比较与 session.require 同一套（见 requireMatch）：布尔归一化，JSON true 等价于
// 字符串 "true"。Require 为空 = 无条件命中（别写这种，用 Cases 即可）。
type RequireCase struct {
	Require map[string]string `yaml:"require"`
	Case    `yaml:",inline"`
}

// Case 一类记录的映射规则（两种模式二选一）：
//   - 整行模式 Emit：一行 → 一条事件，Turn 表示先 ++turn 再产出；
//   - 分片模式 From：指向数组，逐片按 Parts[part.type] 映射；数组落成字符串时用 StringEmit。
type Case struct {
	Turn       bool             `yaml:"turn"`
	Emit       *Emit            `yaml:"emit"`
	From       string           `yaml:"from"`
	Parts      map[string]*Emit `yaml:"parts"`
	StringEmit *Emit            `yaml:"string_emit"`
}

// Emit 一条事件怎么取字段。路径相对当前作用域（整行模式 = 整行；分片模式 = 那个 part）。
type Emit struct {
	Role  string   `yaml:"role"`  // user / assistant / tool
	Kind  string   `yaml:"kind"`  // turn / tool_call / tool_result
	Text  []string `yaml:"text"`  // 文本候选路径（数组值按元素 .text 换行拼；空则整个作用域当文本）
	Tool  []string `yaml:"tool"`  // 工具名候选路径
	Args  []string `yaml:"args"`  // 工具入参路径（按 path_keys 抽文件路径）
	Error []string `yaml:"error"` // 失败标记路径（true → exit_code 1）
	Exit  []string `yaml:"exit"`  // 退出码候选路径

	JSON  bool `yaml:"json"`  // 文本取原始 JSON 字面量（工具入参要原样保留键序与引号）
	Turn  bool `yaml:"turn"`  // 分片模式：产出这条前 ++turn
	Group bool `yaml:"group"` // 分片模式：同类分片合成一条（换行拼，最后产出）
}

var (
	loadOnce sync.Once
	loaded   []Spec
	loadErrs []error
)

// All 全部可用源（内置 + 用户目录，同 id 用户版覆盖内置版）。
// 坏配置不吞：解析失败的 yaml 收进 LoadErrors()，由命令层打印。
func All() []Spec {
	loadOnce.Do(func() { loaded, loadErrs = load() })
	return loaded
}

// LoadErrors 加载期的问题（坏 yaml、字段缺失）。
func LoadErrors() []error {
	loadOnce.Do(func() { loaded, loadErrs = load() })
	return loadErrs
}

// resetCache 仅供测试：改过 sources 目录后重新加载。
func resetCache() {
	loadOnce = sync.Once{}
	loaded, loadErrs = nil, nil
}

// builtinYAMLs 内置源 id → yaml 原文（唯一一份表）：BuiltinIDs / BuiltinYAML 都从它派生，
// 新增/改名内置源只改这里（2027-01-01 债务：之前 id 列表与 switch 是两套口径）。
var builtinYAMLs = map[string]string{
	"pi": piYAML, "claude": claudeYAML, "codex": codexYAML, "dsh": dshYAML,
}

// BuiltinIDs 内置源 id 列表（由 builtinYAMLs 派生，升序）：供 src_test.go 钉住与
// cmd/mnemo 的 builtinSourceIDs（--base 文案顺序）同一批；--base 的 id 判定走 BuiltinYAML。
func BuiltinIDs() []string {
	out := make([]string, 0, len(builtinYAMLs))
	for id := range builtinYAMLs {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// BuiltinYAML 内置源的 yaml 原文（`mnemo src add --base <id>` 用它复制映射规则）。
//
// 为什么暴露原文而不是结构体：用户要拿到的是一份**能改**的 yaml（注释、字段顺序都在），
// 不是一次序列化出来的等价物。
func BuiltinYAML(id string) (string, bool) {
	y, ok := builtinYAMLs[id]
	return y, ok
}

// Get 按 id 取源。
func Get(id string) (Spec, bool) {
	for _, s := range All() {
		if s.ID == id {
			return s, true
		}
	}
	return Spec{}, false
}

// Supported id 是否可用。
func Supported(id string) bool { _, ok := Get(id); return ok }

// IDs 全部源 id（稳定顺序，给 --help / 报错用）。
func IDs() []string {
	specs := All()
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		out = append(out, s.ID)
	}
	return out
}

// RootDir 源的实际根目录：环境变量 > yaml 默认值（展开 ~）。
func (s Spec) RootDir() string {
	if s.Env != "" {
		if v := strings.TrimSpace(os.Getenv(s.Env)); v != "" {
			return v
		}
	}
	return expandHome(expandVars(s.Root))
}

// expandVars 展开 ${VAR} / ${VAR:-默认}（harness 自己的根目录也能重定位，
// 例如 Codex 的 CODEX_HOME）。未设置的变量展开成空串。
func expandVars(p string) string {
	for {
		i := strings.Index(p, "${")
		if i < 0 {
			return p
		}
		j := strings.Index(p[i:], "}")
		if j < 0 {
			return p
		}
		expr := p[i+2 : i+j]
		name, def := expr, ""
		if k := strings.Index(expr, ":-"); k >= 0 {
			name, def = expr[:k], expr[k+2:]
		}
		val := os.Getenv(name)
		if val == "" {
			val = def
		}
		p = p[:i] + val + p[i+j+1:]
	}
}

// Existing 根目录真实存在的源（新用户往往只用过一个 harness）。
func Existing() []Spec {
	var out []Spec
	for _, s := range All() {
		if fi, err := os.Stat(s.RootDir()); err == nil && fi.IsDir() {
			out = append(out, s)
		}
	}
	return out
}

// HomeDir 数据目录（默认 ~/.mnemo，与 store/domain 的约定一致）。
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

// Dir 用户源目录：$MNEMO_HOME/sources（放一份 yaml 就多认一个 harness）。
func Dir() string { return filepath.Join(HomeDir(), "sources") }

func load() ([]Spec, []error) {
	var out []Spec
	var errs []error
	byID := map[string]int{}
	add := func(s Spec, err error) {
		if err != nil {
			errs = append(errs, err)
		} else if i, ok := byID[s.ID]; ok {
			out[i] = s // 后加载的覆盖先加载的（用户目录在内置之后）
		} else {
			byID[s.ID] = len(out)
			out = append(out, s)
		}
	}
	for name, y := range map[string]string{"pi.yaml": piYAML, "claude.yaml": claudeYAML, "codex.yaml": codexYAML, "dsh.yaml": dshYAML} {
		add(parse([]byte(y), name))
	}
	entries, err := os.ReadDir(Dir())
	if err != nil {
		return out, errs // 目录不存在是正常状态（大多数人不会自定义源）
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".yaml") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // 目录顺序不稳定，读入顺序要稳定
	for _, name := range names {
		p := filepath.Join(Dir(), name)
		raw, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
			continue
		}
		add(parse(raw, p))
	}
	return out, errs
}

func parse(raw []byte, origin string) (Spec, error) {
	var s Spec
	if err := yaml.Unmarshal(raw, &s); err != nil {
		return Spec{}, fmt.Errorf("%s: yaml 解析失败: %w", origin, err)
	}
	if err := s.validate(); err != nil {
		return Spec{}, fmt.Errorf("%s: %w", origin, err)
	}
	return s, nil
}

// validate 校验到「跑起来不会静默什么都不采」的程度，并补齐默认值。
func (s *Spec) validate() error {
	if s.ID == "" {
		return errors.New("缺 id")
	}
	if s.Kind == "" {
		s.Kind = "jsonl"
	}
	if s.Kind != "jsonl" {
		return fmt.Errorf("不支持的 kind %q（目前只有 jsonl）", s.Kind)
	}
	if s.Harness == "" {
		s.Harness = s.ID
	}
	if s.Suffix == "" {
		s.Suffix = ".jsonl"
	}
	if s.EndedAt == "" {
		s.EndedAt = "max"
	}
	if s.EndedAt != "max" && s.EndedAt != "tail8" {
		return fmt.Errorf("ended_at 只能是 max 或 tail8（拿到 %q）", s.EndedAt)
	}
	if s.Compression != "" && s.Compression != "zstd" {
		return fmt.Errorf("compression 只能是 zstd（拿到 %q）", s.Compression)
	}
	if len(s.Key) == 0 || len(s.Cases) == 0 {
		return errors.New("缺 key 或 cases")
	}
	// exclude 只能是目录名：写成 `subagent-artifacts/`（gitignore 习惯）或带相对路径时
	// 与 WalkDir 的目录名比较永远不相等 → 静默收进那批假会话。这里直接拒掉并归一化尾斜杠。
	if len(s.Exclude) > 0 {
		clean := make([]string, 0, len(s.Exclude))
		for _, e := range s.Exclude {
			e = strings.TrimSuffix(strings.TrimSpace(e), "/")
			if e == "" {
				return errors.New("exclude 里有空条目")
			}
			if strings.ContainsAny(e, `/\`) {
				return fmt.Errorf("exclude 只能是目录名，不能带路径分隔符（拿到 %q）", e)
			}
			clean = append(clean, e)
		}
		s.Exclude = clean
	}
	if s.Session.FilenameID != "" {
		re, err := regexp.Compile(s.Session.FilenameID)
		if err != nil {
			return fmt.Errorf("session.filename_id 不是合法正则: %w", err)
		}
		s.re = re
	}
	for k, c := range s.Cases {
		if err := c.validate(k); err != nil {
			return err
		}
	}
	for i := range s.RequireCases {
		rc := &s.RequireCases[i]
		if len(rc.Require) == 0 {
			return fmt.Errorf("require_cases[%d] 没有 require（无条件规则请写进 cases）", i)
		}
		if err := rc.Case.validate(fmt.Sprintf("require_cases[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

func (c *Case) validate(key string) error {
	if c == nil {
		return fmt.Errorf("case %q 是空的", key)
	}
	if c.From != "" {
		if len(c.Parts) == 0 && c.StringEmit == nil {
			return fmt.Errorf("case %q 有 from 但既没有 parts 也没有 string_emit", key)
		}
		for pt, e := range c.Parts {
			if err := e.validate(); err != nil {
				return fmt.Errorf("case %q 的 part %q: %w", key, pt, err)
			}
		}
		if c.StringEmit != nil {
			if err := c.StringEmit.validate(); err != nil {
				return fmt.Errorf("case %q 的 string_emit: %w", key, err)
			}
		}
		return nil
	}
	if c.Emit == nil {
		return fmt.Errorf("case %q 既没有 emit 也没有 from", key)
	}
	return c.Emit.validate()
}

func (e *Emit) validate() error {
	if e == nil || e.Role == "" || e.Kind == "" {
		return errors.New("emit 需要 role 与 kind")
	}
	return nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return p
		}
		return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
	}
	return p
}

// filenameRe 文件名 id 正则（没配就返回一个永不匹配的表达式）。
// ValidateYAML 用与加载完全同一套解析器校验一段源声明。
//
// 给 `mnemo src add` 用：生成的 yaml 先回读一遍再落盘 —— 写坏了比不写更糟（那个源会
// 从 sources.All() 里消失，而命令已经打印过"已登记"）。
func ValidateYAML(raw []byte, origin string) error {
	_, err := parse(raw, origin)
	return err
}

func (s Spec) filenameRe() *regexp.Regexp {
	if s.re == nil {
		return neverRe
	}
	return s.re
}

// requireMatch 判断作用域是否满足一组字段条件（布尔归一化：JSON true 等价于字符串 "true"）。
//
// 为什么不能拿 firstStr 比：session.require 与 case 级 require 都可能落在布尔字段上
// （claude 的 isCompactSummary、dsh 的 source.kind 旁的同级布尔位），而 firstStr 只认字符串，
// 布尔永远比不中 —— 于是"true 才算"的条件会把该收的行全丢掉且不报错。
func requireMatch(scope any, req map[string]string) bool {
	for k, want := range req {
		v, ok := valueOf(scope, k)
		if !ok || scalarStr(v) != want {
			return false
		}
	}
	return true
}

// scalarStr 字段值的可比较文本：bool → "true"/"false"，数字 → 十进制，字符串原样。
func scalarStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	}
	return ""
}

// decodeLineRule 一行解码（adapter.go 走这条）：先按 require_cases 的 case 级条件分派，
// 命中即整行走该规则（同一行不再落回 key 分派）；都不命中才走既有的 key→cases。
//
// 与 decode.go 的 decodeLine 返回口径一致（没有 require_cases 时直接复用 decodeLine）。
func (s Spec) decodeLineRule(line []byte, sessionID string, turn *int) (rows []store.EventRow, ts int64, eligible, bad bool) {
	if len(s.RequireCases) == 0 {
		return s.decodeLine(line, sessionID, turn)
	}
	var root map[string]any
	if err := json.Unmarshal(line, &root); err != nil {
		return nil, 0, false, true
	}
	ts = firstTS(root, s.TS)
	if !s.lineEligible(root) {
		return nil, ts, false, false
	}
	raw := json.RawMessage(line)
	for i := range s.RequireCases {
		if requireMatch(root, s.RequireCases[i].Require) {
			return s.decodeCase(root, raw, &s.RequireCases[i].Case, sessionID, turn, ts), ts, true, false
		}
	}
	key := firstStr(root, s.Key)
	if key == "" {
		return nil, ts, true, false
	}
	c := s.Cases[key]
	if c == nil {
		return nil, ts, true, false
	}
	return s.decodeCase(root, raw, c, sessionID, turn, ts), ts, true, false
}

var neverRe = regexp.MustCompile(`\b\B`)
