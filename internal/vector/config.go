package vector

import (
	"os"
	"strings"

	"github.com/nekoleamo/mnemo/internal/store"
)

// Config pro 档 embedding 的目标（**本地或线上都算 pro**，用户拍板）。
//
// 取值优先级：环境变量 > 库里的配置（meta）。**没有内置默认目标**（2026-11-28）：
// 以前回退到作者本机 127.0.0.1:18201 + Qwen3-Embedding-0.6B，在别人的机器上就是
// "pro 档开着、向量路每轮静默失败" —— 默认值必须是"空"，缺口由 doctor / vector build 报出来。
// 为什么要把 URL/模型存进库：换 embedding 服务是**建库级**的决定（向量表是按模型建的，
// 换了就得重建），只靠环境变量意味着每次跑命令都得记得 export，一旦忘了就是
// "用新模型查老向量"（结果没意义）。存进库之后 `vector build` / 召回 / doctor 用同一份配置。
//
// **Key 永不入库**：只在运行时从 `embed_key_env` 指定的环境变量读（默认
// `MNEMO_EMBED_KEY`，可用 `MNEMO_EMBED_KEY_ENV` 覆盖变量名；凭据红线）。
// 库里只存 `embed_key_env`（想看哪个环境变量名）。
//
// 为什么住在 internal/vector 而不是 internal/retrieve（A2 搬迁）：docs 包也要按同一份配置
// 建/查文档段向量，而 `internal/retrieve` 已经 import `internal/docs` —— 反向引用成环。
// retrieve 侧现在是一层 alias（见 retrieve/embedconf.go），行为不变。
type Config struct {
	URL   string
	Model string
	Key   string
	// From 说明每个值从哪来，doctor 要显示（"env" / "db" / "未配置"）
	URLFrom, ModelFrom, KeyEnv string
}

// getenv 便于测试时替换。
var getenv = os.Getenv

// ResolveConfig 解析当前生效的 embedding 配置。
func ResolveConfig(db *store.DB) Config {
	meta := func(k string) string {
		v, err := db.MetaGet(k)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(v)
	}
	cfg := Config{}
	// 与 modelcfg.Get 同源：环境变量 MNEMO_EMBED_KEY_ENV 覆盖 meta 里的 embed_key_env
	cfg.KeyEnv = strings.TrimSpace(getenv("MNEMO_EMBED_KEY_ENV"))
	if cfg.KeyEnv == "" {
		cfg.KeyEnv = meta("embed_key_env")
	}
	if cfg.KeyEnv == "" {
		cfg.KeyEnv = "MNEMO_EMBED_KEY"
	}
	cfg.Key = strings.TrimSpace(getenv(cfg.KeyEnv))

	if v := strings.TrimSpace(getenv("MNEMO_EMBED_URL")); v != "" {
		cfg.URL, cfg.URLFrom = v, "env"
	} else if v := meta("embed_url"); v != "" {
		cfg.URL, cfg.URLFrom = v, "db"
	} else {
		cfg.URL, cfg.URLFrom = "", "未配置"
	}

	if v := strings.TrimSpace(getenv("MNEMO_EMBED_MODEL")); v != "" {
		cfg.Model, cfg.ModelFrom = v, "env"
	} else if v := meta("embed_model"); v != "" {
		cfg.Model, cfg.ModelFrom = v, "db"
	} else {
		cfg.Model, cfg.ModelFrom = "", "未配置"
	}
	return cfg
}

// Configured 是否配了可用的目标（地址与模型名都非空）。
//
// 只在两边都填了才能构造客户端：空地址的请求会变成"相对 URL"错误，
// 那种错误看起来像代码 bug，而不像"你没配"。
func (c Config) Configured() bool {
	return strings.TrimSpace(c.URL) != "" && strings.TrimSpace(c.Model) != ""
}

// Remote 是否是线上服务（本机回环地址之外都算线上；doctor 用它提示"数据会出机器"）。
func (c Config) Remote() bool {
	u := c.URL
	for _, local := range []string{"127.0.0.1", "localhost", "[::1]", "0.0.0.0"} {
		if strings.Contains(u, local) {
			// 端口不同但主机是回环，仍是本地
			rest := u[strings.Index(u, local)+len(local):]
			if rest == "" || strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "/") {
				return false
			}
		}
	}
	return true
}
