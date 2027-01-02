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

// shortSID 渲染文本里会话条目的短 id 形态（笔记/页/文档是完整伪会话 id）。
func shortSID(sid string) string {
	if strings.Contains(sid, ":") || len(sid) <= 8 {
		return sid
	}
	return sid[:8]
}
