// Package modelcfg 所有"要用模型的地方"的统一配置与开关。
//
// 为什么需要它（而不是散落的环境变量）：这个项目有四处会用模型，
// 各有各的配置项与开关，用户根本记不住。散落配置的后果是"某个功能悄悄开着在花钱"
// 或"配了却不生效"。这里把它们收成一张表：
//
//	能力                档位   配置项                        开关
//	vector-embed        pro    embed_url/embed_model/key_env  MNEMO_VECTOR（默认跟随档位）
//	vector-build        pro    同上                          同上（只是离线动作）
//	note-refine         pro    llm_cmd（外部批处理命令）        cap_note_refine（默认关）
//	synth-generate      pro    llm_cmd                        cap_synth_generate（默认关）
//	page-llm            pro    llm_cmd                        cap_page_llm（默认关）
//	card-refine         pro    llm_cmd                        cap_card_refine（默认关）
//
// 两条纪律：
//  1. **key 永不入库**：只存"key 放在哪个环境变量"（embed_key_env）；
//  2. **默认关**：需要模型的能力一律默认关，`mnemo model on <cap>` 才开 ——
//     这样"装了没用"不会悄悄产生费用 —— 常驻服务最容易变成账单里没人看的那一行。
package modelcfg

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// meta 键前缀。
const (
	keyLLMCmd = "llm_cmd" // 外部批处理命令模板（{in} {out} 占位）
	// 可选第二条通道：内置 OpenAI 兼容 chat 客户端（2026-11-28，方案 C）。
	// 与 llm_cmd 二选一，**llm_cmd 优先**（它更可控：谁执行谁付费，可审计）。
	keyLLMEndpoint = "llm_endpoint"  // 例 https://api.x.com/v1
	keyLLMModel    = "llm_model"     // 例 gpt-4o-mini / qwen3-4b-instruct
	keyLLMKeyEnv   = "llm_key_env"   // 只存"key 在哪个环境变量"，默认 MNEMO_LLM_KEY
	keyLLMMaxCalls = "llm_max_calls" // endpoint 通道每轮最多几次调用（默认 6）
	keyEmbedURL    = "embed_url"
	keyEmbedModel  = "embed_model"
	keyEmbedKeyEnv = "embed_key_env"
	keyCapPrefix   = "cap_" // cap_<capKey> = "1"/"0"
)

// Field 一个可配置项。
type Field struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Secret bool   `json:"secret"` // 只存环境变量名，不存值
	EnvOvr string `json:"env_override"`
	Note   string `json:"note"`
}

// Capability 一个"要用模型"的能力及其配置与开关。
type Capability struct {
	Key     string   `json:"key"`
	Name    string   `json:"name"`
	Kind    string   `json:"kind"`
	Enabled bool     `json:"enabled"`
	Default bool     `json:"default"`
	Switch  string   `json:"switch"`   // 能力专属环境变量（空 = 只有 meta cap_<key>）
	EnvOnly bool     `json:"env_only"` // true：开关就是那个变量本身（地址非空即开），meta 开关无效
	Fields  []string `json:"fields"`   // 用到的配置项 key
	Probe   string   `json:"probe"`    // 探活方式（`mnemo model test`）
	Note    string   `json:"note"`
}

// Probe 探活方式：`mnemo model test <cap>` 按它决定"发什么、查什么"。
type Probe string

const (
	ProbeEmbed     Probe = "embed"      // 真发一次 embedding 请求
	ProbeLLM       Probe = "llm"        // llm_cmd 可执行 / 端点可连（二选一）
	ProbeRerank    Probe = "rerank"     // GET <url>/health（本地 cross-encoder）
	ProbeWritePath Probe = "write-path" // 不调模型的写路径：只核档位与会话来源
)

// spec 一个模型能力的"怎么配、怎么开、怎么探"。
//
// 与 tier.All() 的分工：tier 管**能不能用**（档位边界），这里管**怎么配**。
// 遍历的是 `tier.ProCaps()`（要模型的 + 显式 Gate=pro 的），不是 ModelCaps —— 否则 `mcp-remember`
// 这种"零模型但只在 pro"的能力会从 `mnemo model ls` 里消失。
//
// 为什么合成一张表：这三类信息以前分在 `capFields`、`capSwitchEnv`、`cmd/mnemo/model.go`
// 的三处 switch 里，加一条能力要改三个地方 —— 2026-12-04 已经不一致了：
// `model ls` 说 digest「没有开关与配置」，同一个进程里 `model on digest` 却提示缺 4 项配置。
// 现在只有这一张：`TestEveryProCapHasSpec` 会在登记了 tier 能力却忘了配 spec 时变红。
type spec struct {
	Fields []string
	Switch switchSpec
	Probe  Probe
}

// switchSpec 能力开关的形态。
type switchSpec struct {
	Env string // 能力专属环境变量（空 = 只有 meta cap_<key>）
	// EnvOnly 这个变量本身就是开关，且**不看 meta**：rerank-local 的真相是
	// `MNEMO_RERANK_URL` 非空（`retrieve.rerankOn` 判的就是这个）。
	// 不给 meta 开关留口子，是因为留了就是一条死键：敲了 model on，行为一动不动。
	EnvOnly bool
}

// embedFields embedding 家族配置项（向量召回、建向量、文档段向量共用）。
var embedFields = []string{keyEmbedURL, keyEmbedModel, keyEmbedKeyEnv}

// llmFields 两段式 LLM 能力用到的配置项：批处理命令或内置端点，任选其一。
var llmFields = []string{keyLLMCmd, keyLLMEndpoint, keyLLMModel, keyLLMKeyEnv}

var specs = map[string]spec{
	"vector-embed":    {embedFields, switchSpec{Env: "MNEMO_VECTOR"}, ProbeEmbed},
	"vector-build":    {embedFields, switchSpec{Env: "MNEMO_VECTOR"}, ProbeEmbed},
	"doc-vector":      {embedFields, switchSpec{Env: "MNEMO_DOC_VECTOR"}, ProbeEmbed},
	"rerank-local":    {nil, switchSpec{Env: "MNEMO_RERANK_URL", EnvOnly: true}, ProbeRerank},
	"deep-rerank":     {llmFields, switchSpec{Env: "MNEMO_DEEP"}, ProbeLLM},
	"note-refine":     {llmFields, switchSpec{}, ProbeLLM},
	"synth-generate":  {llmFields, switchSpec{}, ProbeLLM},
	"page-llm":        {llmFields, switchSpec{}, ProbeLLM},
	"card-refine":     {llmFields, switchSpec{}, ProbeLLM},
	"fact-extract":    {llmFields, switchSpec{}, ProbeLLM},
	"digest":          {llmFields, switchSpec{}, ProbeLLM},
	"rel-extract":     {llmFields, switchSpec{}, ProbeLLM},
	"note-contradict": {llmFields, switchSpec{}, ProbeLLM},
	"mcp-remember":    {nil, switchSpec{}, ProbeWritePath},
}

// Spec 某能力的"怎么配"（没有登记 = 不属于 pro，探活会明确说不必测）。
func Spec(capKey string) (Capability, bool) {
	for _, c := range tier.ProCaps() {
		if c.Key != capKey {
			continue
		}
		sp := specs[capKey]
		return Capability{
			Key: c.Key, Name: c.Name, Kind: string(c.Kind), Default: c.Default, Note: c.Note,
			Switch: sp.Switch.Env, EnvOnly: sp.Switch.EnvOnly,
			Fields: sp.Fields, Probe: string(sp.Probe),
		}, true
	}
	return Capability{}, false
}

// Caps 列出所有需要模型的能力 + 当前开关状态（供 `mnemo model ls`）。
func Caps(db *store.DB) []Capability {
	pro := tier.ProCaps()
	out := make([]Capability, 0, len(pro))
	for _, c := range pro {
		cap, _ := Spec(c.Key)
		cap.Enabled = Enabled(db, c.Key)
		out = append(out, cap)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Key < out[b].Key })
	return out
}

// Enabled 某能力是否开启。
//
// 优先级：能力专属环境变量（MNEMO_VECTOR）> meta cap_<key> > 默认（关）。
// 为什么环境变量优先：临时试跑不该改库（与档位同一套思路）。
//
// EnvOnly 的能力（rerank-local）例外：开关就是那个变量本身，**不读 meta** ——
// 否则 `model on rerank-local` 会写进一个没人读的 key（本仓反复要防的死键）。
func Enabled(db *store.DB, capKey string) bool {
	// 总开关压过一切（含能力专属环境变量）：`MNEMO_CAP_X=0` 的语义就是"这条能力别跑"。
	if tier.Killed(capKey) {
		return false
	}
	sp := specs[capKey].Switch
	if sp.Env != "" {
		v := strings.TrimSpace(os.Getenv(sp.Env))
		if sp.EnvOnly {
			return v != ""
		}
		if v != "" {
			return v != "0" && !strings.EqualFold(v, "off") && !strings.EqualFold(v, "false")
		}
	}
	if sp.EnvOnly {
		return false
	}
	if v, err := db.MetaGet(keyCapPrefix + capKey); err == nil && v != "" {
		return v != "0"
	}
	c, ok := tier.Lookup(capKey)
	return ok && c.Default
}

// ExplicitOn 这个能力是**用户显式打开**的（meta `cap_<key>=1` 或专属环境变量），
// 而不是"吃默认值"。
//
// 为什么需要区分（2026-12-05）：`doc-vector` 的默认值改成 true 之后，base 档的库每天都会收到
// "能力 doc-vector 开着，但当前档位下它一次都不会跑" —— 那不是用户搞错了，是"默认值"与"档位"
// 两个事实撞在一起。那条告警该指向的是"你以为你开了它"这类误解，而误解只发生在显式打开时。
func ExplicitOn(db *store.DB, capKey string) bool {
	sp := specs[capKey].Switch
	if sp.Env != "" {
		if v := strings.TrimSpace(os.Getenv(sp.Env)); v != "" {
			return v != "0" && !strings.EqualFold(v, "off") && !strings.EqualFold(v, "false")
		}
	}
	if sp.EnvOnly {
		return false
	}
	v, err := db.MetaGet(keyCapPrefix + capKey)
	return err == nil && v != "" && v != "0"
}

// SetEnabled 写开关（meta）。
//
// EnvOnly 的能力没有 meta 开关：返回错误而不是静默写一个死键。
func SetEnabled(db *store.DB, capKey string, on bool) error {
	if sp := specs[capKey].Switch; sp.EnvOnly {
		how := "想关就 unset " + sp.Env
		if on {
			how = "想开就 export " + sp.Env + "=<地址>"
		}
		return fmt.Errorf("%s 的开关就是 %s（地址非空即开）：%s；"+
			"meta 开关对它不生效，所以这里不改库", capKey, sp.Env, how)
	}
	v := "0"
	if on {
		v = "1"
	}
	return db.MetaSet(keyCapPrefix+capKey, v)
}

// Get 读一个配置项（meta 优先，环境变量次之，最后空）。
func Get(db *store.DB, key string) string {
	if v := strings.TrimSpace(os.Getenv(envFor(key))); v != "" {
		return v
	}
	v, _ := db.MetaGet(key)
	return strings.TrimSpace(v)
}

// Set 写一个配置项到 meta。空值表示清除。
func Set(db *store.DB, key, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return db.MetaSet(key, "")
	}
	if !ValidKey(key) {
		return fmt.Errorf("未知配置项 %q（可用：%s）", key, strings.Join(Keys(), ", "))
	}
	return db.MetaSet(key, value)
}

// Keys 所有配置项（`mnemo model set` 的帮助里列出来）。
func Keys() []string {
	return []string{keyEmbedURL, keyEmbedModel, keyEmbedKeyEnv,
		keyLLMCmd, keyLLMEndpoint, keyLLMModel, keyLLMKeyEnv, keyLLMMaxCalls}
}

// ValidKey 校验配置项名。
func ValidKey(k string) bool {
	for _, x := range Keys() {
		if x == k {
			return true
		}
	}
	return false
}

// envFor 配置项对应的环境变量名（用于"环境变量压过 meta"）。
func envFor(key string) string {
	switch key {
	case keyEmbedURL:
		return "MNEMO_EMBED_URL"
	case keyEmbedModel:
		return "MNEMO_EMBED_MODEL"
	case keyEmbedKeyEnv:
		return "MNEMO_EMBED_KEY_ENV"
	case keyLLMCmd:
		return "MNEMO_LLM_CMD"
	case keyLLMEndpoint:
		return "MNEMO_LLM_ENDPOINT"
	case keyLLMModel:
		return "MNEMO_LLM_MODEL"
	case keyLLMKeyEnv:
		return "MNEMO_LLM_KEY_ENV"
	case keyLLMMaxCalls:
		return "MNEMO_LLM_MAX_CALLS"
	}
	return ""
}

// Fields 当前全部配置项的值（`mnemo model ls` 的表格）。
func Fields(db *store.DB) []Field {
	return []Field{
		{Key: keyEmbedURL, Value: Get(db, keyEmbedURL), EnvOvr: "MNEMO_EMBED_URL",
			Note: "embedding 服务地址（本机 http://127.0.0.1:18201 或线上 OpenAI 兼容）"},
		{Key: keyEmbedModel, Value: Get(db, keyEmbedModel), EnvOvr: "MNEMO_EMBED_MODEL",
			Note: "embedding 模型名（如 Qwen3-Embedding-0.6B）"},
		{Key: keyEmbedKeyEnv, Value: Get(db, keyEmbedKeyEnv), Secret: true, EnvOvr: "MNEMO_EMBED_KEY_ENV",
			Note: "线上服务的 key 放在哪个环境变量（只存变量名，key 本身永不入库）"},
		{Key: keyLLMCmd, Value: Get(db, keyLLMCmd), EnvOvr: "MNEMO_LLM_CMD",
			Note: "离线 LLM 任务的批处理命令模板，用 {in} {out} 占位（mnemo 自己不发请求）；与 llm_endpoint 二选一，**它优先**"},
		{Key: keyLLMEndpoint, Value: Get(db, keyLLMEndpoint), EnvOvr: "MNEMO_LLM_ENDPOINT",
			Note: "可选：内置 OpenAI 兼容 chat 端点（如 https://api.x.com/v1）。配了它 mnemo 会自己发请求（只在离线任务与 --deep）"},
		{Key: keyLLMModel, Value: Get(db, keyLLMModel), EnvOvr: "MNEMO_LLM_MODEL",
			Note: "端点通道的模型名（必须与服务端一致）"},
		{Key: keyLLMKeyEnv, Value: Get(db, keyLLMKeyEnv), EnvOvr: "MNEMO_LLM_KEY_ENV", Secret: true,
			Note: "端点通道的 key 放在哪个环境变量（默认 MNEMO_LLM_KEY；key 本身永不入库）"},
		{Key: keyLLMMaxCalls, Value: Get(db, keyLLMMaxCalls), EnvOvr: "MNEMO_LLM_MAX_CALLS",
			Note: "端点通道每轮最多几次调用（默认 6）——批处理一条命令能吃一批，端点是一问一答，上限要更小"},
	}
}

// Endpoint 端点通道配置（llm_endpoint + llm_model + key），空表示没配。
//
// 为什么单独给个结构：调用方要判断"这轮走哪条通道"，而两个 key 必须同时齐了才算可用。
type Endpoint struct {
	URL    string
	Model  string
	Key    string
	KeyEnv string
}

// LLMEndpoint 解析端点通道；URL 或 Model 任一为空 = 没配。
func LLMEndpoint(db *store.DB) Endpoint {
	keyEnv := Get(db, keyLLMKeyEnv)
	if keyEnv == "" {
		keyEnv = "MNEMO_LLM_KEY"
	}
	return Endpoint{
		URL:    Get(db, keyLLMEndpoint),
		Model:  Get(db, keyLLMModel),
		Key:    strings.TrimSpace(os.Getenv(keyEnv)),
		KeyEnv: keyEnv,
	}
}

// Configured 端点通道是否可用（地址与模型都有）。
func (e Endpoint) Configured() bool {
	return strings.TrimSpace(e.URL) != "" && strings.TrimSpace(e.Model) != ""
}

// RemoteEndpoint 端点是否在回环之外（线上服务要 key，本机 llama.cpp/ollama 不需要）。
func RemoteEndpoint(u string) bool {
	for _, local := range []string{"127.0.0.1", "localhost", "[::1]", "0.0.0.0"} {
		if strings.Contains(u, local) {
			rest := u[strings.Index(u, local)+len(local):]
			if rest == "" || strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "/") {
				return false
			}
		}
	}
	return true
}

// MaxCalls endpoint 通道每轮上限（默认 6，最小 1）。
func MaxCalls(db *store.DB) int {
	if v, err := strconv.Atoi(Get(db, keyLLMMaxCalls)); err == nil && v > 0 {
		return v
	}
	return 6
}

// Run 把 llm_cmd 模板实例化成可执行命令（{in}/{out} 占位）。
//
// 为什么是"外部命令"而不是内置 HTTP 调用：mnemo 的纪律是"自己不发模型请求"，
// 批处理（免费通道 / 官方 SDK / 本地 llama.cpp）用户自己最清楚怎么调。
func Run(cmdTemplate, in, out string) (string, []string) {
	parts := strings.Fields(cmdTemplate)
	if len(parts) == 0 {
		return "", nil
	}
	var args []string
	for _, a := range parts[1:] {
		a = strings.ReplaceAll(a, "{in}", in)
		a = strings.ReplaceAll(a, "{out}", out)
		args = append(args, a)
	}
	return parts[0], args
}
