package extract

import (
	"strings"
	"sync"

	"github.com/nekoleamo/mnemo/internal/domain"
)

// Profile 一套"结论标记 + 类型学"（语言包/域包）。
//
// 数据来源是 `internal/domain` 的域包（YAML），这里只是**运行时视图**：
// 抽取算法（标记命中 → 自包含性判据 → 去重）不关心包从哪来。
//
// 为什么保留这个结构而不直接用 domain.Pack：抽取层不该知道 YAML/文件/embed 的存在，
// 也不该被包格式的演化拖着改（包加字段时只改转换函数）。
type Profile struct {
	Name      string
	Desc      string
	Markers   []Marker
	Negatives []string
	Pronouns  []string
	Kinds     []string
}

// Marker 一条标记规则。
type Marker struct {
	Words  []string
	Kind   string
	Weight float64
}

// DefaultProfile 默认语言包（与历史行为一致）。
const DefaultProfile = "zh-coding"

// 缓存：Scan 会对每条事件调 Extract，每次重读 YAML 太浪费（一次扫描几千次）。
// 进程内只读一次包文件；换包需要重启进程（与"配置改了要重启"同一套直觉）。
var (
	profileCache sync.Map // name → Profile
	namesOnce    sync.Once
	namesCache   []string
)

// GetProfile 按名字取语言包；空名 = 默认；未知名字回默认（配置写错不该 panic）。
func GetProfile(name string) Profile {
	key := strings.TrimSpace(name)
	if v, ok := profileCache.Load(key); ok {
		return v.(Profile)
	}
	p, err := domain.Load(key)
	if err != nil {
		// 包坏了不能静默抽空：回默认包，让抽取继续（doctor 会报包的问题）
		p, _ = domain.Load(DefaultProfile)
	}
	prof := Profile{
		Name:      p.Name,
		Desc:      p.Description,
		Negatives: p.Extract.Negatives,
		Pronouns:  p.Extract.Pronouns,
		Kinds:     p.Extract.Kinds,
	}
	for _, m := range p.Extract.Markers {
		prof.Markers = append(prof.Markers, Marker{Words: m.Words, Kind: m.Kind, Weight: m.Weight})
	}
	profileCache.Store(key, prof)
	return prof
}

// ProfileNames 所有语言包名（`note propose --profile` 的帮助与校验用）。
func ProfileNames() []string {
	namesOnce.Do(func() {
		namesCache = domain.Names()
		if len(namesCache) == 0 {
			namesCache = []string{DefaultProfile}
		}
	})
	return namesCache
}

// ValidProfile 名字是否合法（空 = 默认，也算合法）。
func ValidProfile(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return true
	}
	for _, x := range ProfileNames() {
		if x == n {
			return true
		}
	}
	return false
}
