package retrieve

import (
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/nekoleamo/mnemo/internal/store"
)

// Prior 打分先验的权重。全部走环境变量，方便离线扫参（默认值即"线上配置"）。
//
// 注：以前这里有个 `var getenv = os.Getenv` 给测试打桩用；现在测试统一走 `t.Setenv`，
// 那个变量成了死代码（staticcheck U1000），已删。
//
// 为什么要先验：RRF 只认名次，候选路里"整段文本里出现过查询词"的会话权重是一样的，
// 于是「标题就是这句话」的会话与「某条 tool 输出里碰巧提到」的会话同分。
type Prior struct {
	TitleBoost float64 // 标题包含查询词
	PathBoost  float64 // 事件路径包含查询词
	TurnBoost  float64 // 命中 user/assistant turn（而非 tool 输出）
	AdminBoost float64 // 命中 tool_call（命令行类查询的主要落点）
}

// PriorFromEnv 读环境变量（未设置用默认值）。
func PriorFromEnv() Prior {
	return Prior{
		TitleBoost: envFloat("MNEMO_PRIOR_TITLE", 0.040),
		PathBoost:  envFloat("MNEMO_PRIOR_PATH", 0.020),
		TurnBoost:  envFloat("MNEMO_PRIOR_TURN", 0.0),
		AdminBoost: envFloat("MNEMO_PRIOR_TOOLCALL", 0.0),
	}
}

// eventBonus 单条事件的先验加分。
func (p Prior) eventBonus(norm string, m evMeta) float64 {
	var b float64
	if p.PathBoost != 0 && m.path != "" && norm != "" {
		if strings.Contains(strings.ToLower(m.path), norm) {
			b += p.PathBoost
		}
	}
	if p.TurnBoost != 0 && m.kind == "turn" {
		b += p.TurnBoost
	}
	if p.AdminBoost != 0 && m.kind == "tool_call" {
		b += p.AdminBoost
	}
	return b
}

// 库内权重（meta.weights_json）的进程内快照。
//
// 为什么要全局：排序先验散在十几处调用点，把每个调用点都改成 "传入一个 weights 结构"
// 是一次大改，而收益只是避免一个全局变量。取舍写在 docs/权重与校准.md：
// 同一进程里同时开两个权重不同的库（bench dual 那种）时"后打开的赢" —— 与现有的
// 环境变量覆盖同一性质（也是进程级），但至少不要求用户记得 source。
var (
	weightMu sync.RWMutex
	metaW    map[string]float64
)

// LoadWeights 从库里读权重（每次 New(Recaller) 调一次；没有就清空快照）。
func LoadWeights(db *store.DB) {
	w, err := db.Weights()
	if err != nil {
		w = nil
	}
	weightMu.Lock()
	metaW = w
	weightMu.Unlock()
}

// weightValue 三级优先：环境变量（临时覆盖）> 库内权重（校准产物）> 代码默认。
func weightValue(key string) (float64, bool) {
	weightMu.RLock()
	v, ok := metaW[key]
	weightMu.RUnlock()
	return v, ok
}

// envFloat 读一个浮点先验：环境变量 > 库内权重 > 默认值。
//
// 名字保留 envFloat 是历史原因（40 多个调用点），语义已经是"先验权重取值"。
func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return def
		}
		return f
	}
	if f, ok := weightValue(key); ok {
		return f
	}
	return def
}

// envStr 读字符串型旋钮（注册表 kind=string 的那几个）。
//
// 与 envFloat/envInt 分开：它们会先查库内权重（`mnemo config weights set`），
// 而逗号分隔的来源清单不是可校准的数，只有环境变量这一个入口。
// 用 LookupEnv 而不是 Getenv：字符串型旋钮需要一个明确的"关" —— 显式设成空串表示
// 一条都不挡（A/B 排除策略时要用），未设置才取默认值。
func envStr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(v)
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return def
		}
		return n
	}
	if f, ok := weightValue(key); ok {
		return int(f)
	}
	return def
}
