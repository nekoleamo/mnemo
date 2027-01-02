package retrieve

import (
	"sort"
	"strings"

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
	for _, h := range hits {
		if h.Tail {
			continue
		}
		if keptSet[h.SessionID] {
			// 进了 kept 却没出现在渲染文本里 = 被预算裁掉了。
			// rendered 为空（预算极小/裁剪把正文裁空）时同理：kept 全部按被裁处理，
			// 不能因 rendered=="" 就一条都不记，否则近失信号整体丢失。
			if rendered == "" || !strings.Contains(rendered, shortSID(h.SessionID)) {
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

// shortSID 渲染文本里会话条目的短 id 形态：与渲染侧 cmd/mnemo 的 shortSession **同一口径**。
//
// 两个要点都不能省（2027-01-01 债务）：
//   - 一律截前 8 字节，**伪会话 id 带冒号也一样**（渲染侧 `note:1234567` → `note:123`）；
//     以前这里见冒号就原样返回，渲染文本里只有短形态 → 已进 kept 的笔记/页/文档命中
//     永远匹配不上，被误记成「被预算裁掉」的 near-miss。
//   - 控制字符要剔（渲染侧拼进注入块前剔掉），不剔的话带控制符的 id 同样永远匹配不上。
func shortSID(sid string) string {
	if len(sid) > 8 {
		sid = sid[:8]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, sid)
}
