// Package redact 在**入库**时把高置信度的凭据形态打码。
//
// 为什么这个包必须存在（这是产品逻辑，不是安全洁癖）：
// mnemo 采的是 agent 的完整会话记录，而 agent 的会话里**天然**会出现密钥 ——
// `export OPENAI_KEY=sk-…`、`curl -H "Authorization: Bearer …"`、贴一段 `.env`、
// 调试私钥文件。原样入库之后，这段文本会沿着三条路扩散出去：
//
//	① 注入给另一个 harness 的上下文（同一台机器上的第二个 agent 不该因为你查过
//	   "上次怎么部署"而看到你的 key）；
//	② `mnemo sync` 搬结论层（笔记/页/查询）到另一台机器；
//	③ 备份/分享整个 .db 文件 —— 这是开源记忆产品最常见的"发给别人看看"动作。
//
// 所以打码点只能是**写库那一处**（store.InsertEvents），而不是注入时 —— 注入时打码
// 只是把泄露绕到同步与备份上去了。
//
// 设计取舍（宁少不多）：
//   - 只收**高置信度**模式（各家 key 的字面前缀、PEM 私钥块、URL 内嵌口令、
//     `key = 长串` 这种赋值形态）。不做"高熵字符串"猜测：那条会误伤 UUID、哈希、
//     压缩数据，把语料打成一堆 *** —— 记忆产品改造用户语料的代价比漏一条更大。
//   - 打码保留前后各几位（`sk-1…f9a2`）：用户要能认出"这里原本有个 key"，
//     否则排障时只会看到一坨星号。
//   - 确定性：同一输入永远同一输出 —— 事件去重用的是归一化文本的 hash，
//     打码不确定会让同一会话重复索引时产生重复事件。
//   - 可关（`MNEMO_REDACT=0`）：有人就是要原样留档，那是他的选择。
package redact

import (
	"os"
	"regexp"
	"strings"
)

// Pattern 一条打码规则。Name 进命中统计（doctor / `mnemo redact` 用它说"命中了什么"）。
type Pattern struct {
	Name string
	Re   *regexp.Regexp
	// Group 要打码的子组（0 = 整个匹配）；其余部分原样保留（如 `Bearer ` 前缀、`key=`）。
	Group int
	// Marker 非空时整段替换成它（多行块用，留头留尾对 PEM 没意义）。
	Marker string
}

// Patterns 高置信度凭据形态。顺序有意义：先打长块（PEM），再打具体前缀。
var Patterns = []Pattern{
	// 多行私钥块用固定标记：留头留尾对 PEM 没意义，而且标记本身不能长得像 PEM
	// （否则第二次扫描又会命中 —— 打码必须幂等）。
	{Name: "pem-private-key", Re: regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), Marker: "⟪已打码：PEM 私钥⟫"},
	{Name: "openai", Re: regexp.MustCompile(`\bsk-(?:ant-|proj-)?[A-Za-z0-9_-]{16,}`)},
	{Name: "anthropic", Re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{16,}`)},
	{Name: "github", Re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)},
	{Name: "aws", Re: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{Name: "google", Re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}`)},
	{Name: "slack", Re: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	{Name: "jwt", Re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},
	// Bearer xxx / Authorization: xxx —— 前缀保留，只打码令牌本身
	{Name: "bearer", Re: regexp.MustCompile(`(?i)\b(bearer\s+)([A-Za-z0-9._~+/=-]{20,})`), Group: 2},
	// URL 内嵌口令：scheme://user:pass@host
	{Name: "url-password", Re: regexp.MustCompile(`://([^/\s:@]+):([^/\s@]{4,})@`), Group: 2, Marker: "***"},
	// 赋值形态：api_key = "…" / SECRET: … / password=…
	{Name: "assignment", Re: regexp.MustCompile(`(?i)\b(api[_-]?key|apikey|secret|secret[_-]?key|password|passwd|access[_-]?key|auth[_-]?token|token)\b(\s*[:=]\s*)["']?([A-Za-z0-9._~+/=-]{16,})`), Group: 3},
}

// Enabled 打码是否开启（默认开；`MNEMO_REDACT=0` 关）。
func Enabled() bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv("MNEMO_REDACT"))) {
	case "0", "off", "false", "no":
		return false
	}
	return true
}

// Hits 一条文本命中了哪些模式（按 Patterns 顺序，去重）。
func Hits(s string) []string {
	var out []string
	for _, p := range Patterns {
		if p.Re.MatchString(s) {
			out = append(out, p.Name)
		}
	}
	return out
}

// Count 命中条数（只数不改，医生/审计用）。
func Count(s string) int {
	n := 0
	for _, p := range Patterns {
		n += len(p.Re.FindAllStringIndex(s, -1))
	}
	return n
}

// Apply 打码并返回命中条数。
func Apply(s string) (string, int) {
	n := 0
	for _, p := range Patterns {
		out := p.Re.ReplaceAllStringFunc(s, func(m string) string {
			n++
			if p.Group == 0 {
				if p.Marker != "" {
					return p.Marker
				}
				return mask(m)
			}
			sub := p.Re.FindStringSubmatch(m)
			if len(sub) <= p.Group {
				return m
			}
			// 分组替换：Marker 非空就用它（URL 口令用定长 ***），否则留前后各 4 位。
			// 两种替换都必须**不再匹配本模式**，否则 scan → apply 不收敛。
			rep := mask(sub[p.Group])
			if p.Marker != "" {
				rep = p.Marker
			}
			return strings.Replace(m, sub[p.Group], rep, 1)
		})
		s = out
	}
	return s, n
}

// mask 保留前后几位，中间换成 …：用户排障时要能认出"这里原本有个 key"。
//
// 短串（<12）全部打成 ***：留头留尾等于把整串交出去一半。
func mask(s string) string {
	r := []rune(s)
	if len(r) < 12 {
		return "***"
	}
	return string(r[:4]) + "…" + string(r[len(r)-4:])
}
