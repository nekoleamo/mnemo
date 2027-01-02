package retrieve

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nekoleamo/mnemo/internal/store"
)

// CollectNearMiss 收集被 minScore / 预算裁剪掉的候选（P1 near-miss 通道）。
//
// 脱敏口径同 keys 纪律：只带 sid + score，不带标题/正文；cap 5 条/轮。
// 预算裁剪靠 rendered 文本里有没有该条目的短 id 判断（渲染格式 `- … · 短id`）。
func CollectNearMiss(hits []Hit, kept []Hit, rendered string, minScore float64, cap int) []store.NearMiss {
	if cap <= 0 {
		cap = 5
	}
	keptSet := make(map[string]bool, len(kept))
	for _, h := range kept {
		keptSet[h.SessionID] = true
	}
	seen := map[string]bool{}
	var out []store.NearMiss
	add := func(sid string, score float64) {
		if sid == "" || seen[sid] {
			return
		}
		seen[sid] = true
		out = append(out, store.NearMiss{SID: sid, Score: score})
	}
	// 渲染文本里每个短 id 出现几次（按字段边界匹配，见 countRenderedShortID）。
	// 逐条消费：两个 kept 共享同一短前缀（截前 8 字节碰撞）而只渲染了一条时，
	// 另一条仍要被判成「被预算裁掉」，不能因为字符串出现过一次就两条都算已渲染。
	renderedCounts := map[string]int{}
	for _, h := range hits {
		if h.Tail || !keptSet[h.SessionID] {
			continue
		}
		short := shortSID(h.SessionID)
		if _, ok := renderedCounts[short]; !ok {
			renderedCounts[short] = countRenderedShortID(rendered, short)
		}
	}
	for _, h := range hits {
		if h.Tail {
			continue
		}
		if keptSet[h.SessionID] {
			// 进了 kept 却没出现在渲染文本里 = 被预算裁掉了。
			// rendered 为空（预算极小/裁剪把正文裁空）时同理：kept 全部按被裁处理，
			// 不能因 rendered=="" 就一条都不记，否则近失信号整体丢失。
			short := shortSID(h.SessionID)
			if renderedCounts[short] > 0 {
				renderedCounts[short]--
			} else {
				add(h.SessionID, h.Score)
			}
			continue
		}
		if h.Score < minScore {
			add(h.SessionID, h.Score)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].SID < out[j].SID
	})
	if len(out) > cap {
		out = out[:cap]
	}
	return out
}

// countRenderedShortID 数渲染文本里短 id 作为**完整字段**出现几次。
//
// 不能直接 strings.Contains：短 id 截前 8 字节，一个较短的 id 可能是另一条更长
// 短 id 的前缀（`short` vs `short-00`），子串匹配会把后者当成前者已渲染。
// 渲染侧条目形如 `- 标题 · 项目 · 短id` / `- 标题 · 项目 · 短id：摘要` /
// `- 标题 · 项目 · 短id(待核)`，所以要求前面是 ` · `、后面是行尾 / `：` / `(待核)` / 空白。
func countRenderedShortID(rendered, short string) int {
	if short == "" {
		return 0
	}
	n := 0
	for off := 0; off < len(rendered); {
		i := strings.Index(rendered[off:], short)
		if i < 0 {
			break
		}
		start := off + i
		end := start + len(short)
		if strings.HasSuffix(rendered[:start], " · ") {
			rest := rendered[end:]
			if rest == "" || strings.HasPrefix(rest, "\n") || strings.HasPrefix(rest, "\r") ||
				strings.HasPrefix(rest, "：") || strings.HasPrefix(rest, "(待核)") ||
				strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\t") {
				n++
			}
		}
		off = start + 1
	}
	return n
}

// shortSID 渲染文本里会话条目的短 id 形态：与渲染侧 cmd/mnemo 的 shortSession **同一口径**。
//
// 两个要点都不能省（2027-01-01 债务）：
//   - 一律截前 8 字节，**伪会话 id 带冒号也一样**（渲染侧 `note:1234567` → `note:123`）；
//     以前这里见冒号就原样返回，渲染文本里只有短形态 → 已进 kept 的笔记/页/文档命中
//     永远匹配不上，被误记成「被预算裁掉」的 near-miss。
//   - 控制字符要剔（渲染侧拼进注入块前剔掉），不剔的话带控制符的 id 同样永远匹配不上。
func shortSID(sid string) string { return ShortID(sid) }

// ShortID 会话短 id 的**唯一**口径（渲染侧 shortSession 与 near-miss 共用）：
// 截前 8 字节 + 剔除控制符 / 空白 / 格式符（含双向控制 U+202E）/ 字段分隔符 `·` `：`，
// 保留 ASCII `:`（`note:123` 这类伪会话 id 靠它识别）。
func ShortID(id string) string {
	// 先剔分隔符/控制/空白/格式符，再按 UTF-8 边界截到 8 字节以内：
	// 反过来（先截再剔）会把短 id 削成不足 8 字节，破坏可解析契约且增加前缀碰撞。
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || r == '·' || r == '：' {
			return -1
		}
		return r
	}, id)
	var b strings.Builder
	n := 0
	for _, r := range clean {
		sz := utf8.RuneLen(r)
		if sz < 0 {
			sz = 1
		}
		if n+sz > 8 {
			break
		}
		b.WriteRune(r)
		n += sz
	}
	return b.String()
}
