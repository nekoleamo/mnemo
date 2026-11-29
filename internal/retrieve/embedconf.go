package retrieve

import (
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// EmbedConfig 见 vector.Config 的说明（2026-11-29 A2 把这段下移到 internal/vector，
// 因为 docs 包建/查文档段向量要用同一份配置，而 retrieve 已经 import docs）。
//
// 这里保留一层别名而不是让所有调用点改 import：`retrieve.ResolveEmbed` 是召回侧
// 三十多处的入口，改签名只会制造噪音，语义一个字没变。
type EmbedConfig = vector.Config

// ResolveEmbed 解析当前生效的 embedding 配置（实现见 vector.ResolveConfig）。
func ResolveEmbed(db *store.DB) EmbedConfig {
	return vector.ResolveConfig(db)
}
