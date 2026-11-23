// 引用链 1-hop 传播（只走一跳的图传播）。
//
// 动机：八条信号族互相不知情，融合只认名次。而"同一个决定"往往在库里有两处证据 ——
// 过程会话（A 里讨论出的结论）和结论笔记（人确认过的 note），笔记之间已经有边
// （`note_links`，零模型 bigram 建边）。于是：命中会话 A → A 的笔记 → 笔记的邻居 →
// 邻居笔记所属的会话 B，说明 A 和 B 讲的是同一件事，给 B 一点加成。
//
// 为什么只**加成**、不引入新会话：引入新会话等于多了一条"发现"通道，而发现类通道在这份
// 语料上一向是 precision 杀手（向量 w=4.0、页成员、卡路都演过同一出）。1-hop 的价值是
// 在已经排进来的候选里把"同源证据"往前挪一点。
//
// 默认关（MNEMO_ONEHOP=0）。1 = 只在词法饿着时跑（词法候选 < MNEMO_ONEHOP_WEAK），
// 2 = 总是跑（用于 bench 对照）。达不到验收标准（needles/xling 不掉、复述 @1 ≥ +2）就保持默认关。
package retrieve

import "context"

// oneHopMode 1-hop 的三种档位（默认 0 = 关）。
func oneHopMode() int { return envInt("MNEMO_ONEHOP", 0) }

// oneHopGate 这轮要不要传播。
//
// 为什么默认只在"词法饿着"时跑：词法候选少 = 查询与语料词面不重叠（复述/释义类），
// 正是链接能补的那一类；词法本来就命中一片的查询再传播，只会把不相干的同源会话往前挤。
func (r *Recaller) oneHopGate(lexicalCands int) bool {
	switch oneHopMode() {
	case 2:
		return true
	case 1:
		return lexicalCands < envInt("MNEMO_ONEHOP_WEAK", 5)
	default:
		return false
	}
}

// oneHopBonus 种子会话的引用链邻居（会话 → 最高边权 0~1）。
//
// 出错就当作没有邻居：传播是"锦上添花"的通道，不该让一次查询因为 note_links 表的问题整体失败。
func (r *Recaller) oneHopBonus(ctx context.Context, seeds []string) map[string]float64 {
	if len(seeds) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return nil
	}
	m, err := r.db.NoteNeighborSessions(seeds, 50)
	if err != nil {
		return nil
	}
	return m
}
