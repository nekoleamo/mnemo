// 深挖重排的缓存键（见 schema 的 deep_cache 表）：把"查询"与"候选集"各压成一个短 hash。
//
// 为什么不缓存"最终文本"：文本依赖 mode 的字节预算（120 / 800 / 4K 三档），
// 而重排结果只依赖候选 —— 缓存排名可以让所有 mode 复用，缓存文本只能给一个 mode 用。
package deep

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// QHash 归一化查询的短 hash（前 8 字节 hex）。
//
// 归一化走 `store.Normalize`，与召回侧同一个函数 —— 否则"沙箱 构建"与"沙箱构建"
// 会变成两条缓存，命中率凭空掉一半。
func QHash(q string) string {
	sum := sha256.Sum256([]byte(store.CacheKey(q)))
	return hex.EncodeToString(sum[:8])
}

// CandHash 候选集（**顺序 + 会话 id**）的短 hash。
//
// 顺序进 hash 是有意的：候选顺序变了（RRF 分数抖动）就说明这次深挖的输入与上次不同，
// 沿用旧排名等于用错误的输入解释输出。代价是命中率低一些，换来的是"命中一定是真命中"。
// 空集合返回空串（调用方据此不写缓存）。
func CandHash(hits []retrieve.Hit) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.SessionID)
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

// ApplyRanked 按缓存的排名重排 hits，**长度不变**。
//
// 缓存的 ranked 里可能有已经不存在的会话（软删/忘了），hits 里也可能有 ranked 没提到的
// （候选集 hash 相同理论上不会，但缓存是可能被手改/半写的数据）—— 两种偏差都要兜住：
// 先按 ranked 放，再把剩下的按原顺序接在尾部。
func ApplyRanked(hits []retrieve.Hit, ranked []string) []retrieve.Hit {
	if len(hits) < 2 || len(ranked) == 0 {
		return hits
	}
	byID := make(map[string]retrieve.Hit, len(hits))
	for _, h := range hits {
		byID[h.SessionID] = h
	}
	out := make([]retrieve.Hit, 0, len(hits))
	used := make(map[string]struct{}, len(hits))
	for _, sid := range ranked {
		if h, ok := byID[sid]; ok {
			if _, dup := used[sid]; dup {
				continue
			}
			out = append(out, h)
			used[sid] = struct{}{}
		}
	}
	for _, h := range hits {
		if _, ok := used[h.SessionID]; !ok {
			out = append(out, h)
		}
	}
	return out
}

// CacheOn 缓存是否启用（`MNEMO_DEEP_CACHE=0` 关）。**默认开**：
//
// 它不是模型能力，是缓存 —— 只在显式 `--deep` / `deep:true` 时被读，未命中时行为与
// 没有缓存完全一致（一次 16 s 的往返都不省，也不多花）。
func CacheOn() bool {
	v := strings.TrimSpace(os.Getenv("MNEMO_DEEP_CACHE"))
	return v != "0" && !strings.EqualFold(v, "off") && !strings.EqualFold(v, "false")
}

// CacheGet 命中则返回按缓存排名重排后的 hits（长度不变）。
//
// 两个 hash 都参与判定：查询相同但候选集变了就 miss —— 那说明库内容变了，
// 旧排名对新候选不成立（见 deep_cache 的注释）。
func CacheGet(db *store.DB, q string, hits []retrieve.Hit) ([]retrieve.Hit, store.DeepCacheEntry, bool) {
	if !CacheOn() || len(hits) < 2 {
		return hits, store.DeepCacheEntry{}, false
	}
	e, ok, err := db.GetDeepCache(QHash(q), CandHash(hits))
	if err != nil || !ok {
		return hits, store.DeepCacheEntry{}, false
	}
	return ApplyRanked(hits, e.Ranked), e, true
}

// CachePut 写缓存（hits 是**重排前**的候选，ranked 是重排后的）。
// 任何一步失败都静默：缓存是增强，写不进去只该让下次慢 16 s。
func CachePut(db *store.DB, q string, hits, ranked []retrieve.Hit, tmpl string) {
	if !CacheOn() || len(hits) < 2 || len(ranked) == 0 {
		return
	}
	ch := CandHash(hits)
	if ch == "" {
		return
	}
	ids := make([]string, 0, len(ranked))
	for _, h := range ranked {
		ids = append(ids, h.SessionID)
	}
	_ = db.PutDeepCache(store.DeepCacheEntry{
		QHash: QHash(q), CandHash: ch, QNorm: store.CacheKey(q),
		Ranked: ids, Model: batchModelLabel(tmpl),
	})
}

// batchModelLabel 从批处理命令里取一个"人认得出"的标签（前两段）。
//
// 目的只是让 `mnemo deep cache --ls` 能看出"这条排名是谁产的" ——
// 换模型之后旧结果还在缓存里，得能分辨。
func batchModelLabel(tmpl string) string {
	f := strings.Fields(tmpl)
	switch len(f) {
	case 0:
		return ""
	case 1:
		return filepath.Base(f[0])
	}
	return filepath.Base(f[0]) + " " + f[1]
}

// CacheNote 一句人话：这条排名是什么时候、谁产的（给 CLI/MCP 的回显用）。
func CacheNote(e store.DeepCacheEntry) string {
	age := "刚刚"
	if d := time.Since(time.UnixMilli(e.BuiltAt)); d > time.Minute {
		age = time.Duration(d).Round(time.Minute).String() + "前"
	}
	who := e.Model
	if who == "" {
		who = "未知来源"
	}
	return "深挖重排：缓存命中（" + age + " · " + who + "）"
}
