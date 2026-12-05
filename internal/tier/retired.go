package tier

import "strings"

// Retired 已删除的通道（做过、量过、判否，**连代码带数据表一起删了**）。
//
// 为什么要留这份清单：负结果是这个项目最贵的资产 —— 每一条都花过一轮评测。
// 只写在文档里会漂（这正是 v11 之后再没人核对过它），所以搬进代码，由 `model ls --format md`
// 生成、`TestDocRetiredTableUpToDate` 比对。
//
// 纪律：**退役的通道不进 All()**。它们是"不存在的东西"，混进能力表会让 `model ls`
// 显示一堆永远不会跑的条目（想让它们回来，得重新做一遍实验，不是把这里的名字抄回去）。
type RetiredCap struct {
	Name string // 人看的名字
	Key  string // 曾经的开关（没有开关的写 "—"）
	Why  string // 为什么删（带 § 或日期，便于回查那次实验）
	When string // 删除日期（YYYY-MM-DD）
}

// retired 退役清单（按删除时间排序）。
var retired = []RetiredCap{
	{"锚点/关联词库", "MNEMO_PRIOR_ANCHOR", "精确集微负收益（bench-tuning §19）", "2026-11-24"},
	{"会话级伪文档", "MNEMO_PRIOR_PSEUDO", "零收益（§24）", "2026-11-24"},
	{"抽取式伪页", "MNEMO_PRIOR_PSEUDOPAGE", "零收益（§26）", "2026-11-24"},
	{"PRF 伪相关反馈", "MNEMO_PRF", "零收益（§21）", "2026-11-24"},
	{"LSA 召回通道", "MNEMO_PRIOR_LSA", "复述集 0/0/1 完全不变（§18/§30）", "2026-11-24"},
	{"聚类页参与召回", "MNEMO_PAGE_CLUSTER", "负收益：精确集 859→849→812（§32）", "2026-11-24"},
	{"LSA 聚类底座", "—", "只给 page build 提供簇，而页聚类不参与召回；8 s 重建 / 42 MB 表。" +
		"换成「项目 + 时间窗 + 标题词 Jaccard」（`internal/retrieve/cluster.go`）", "2026-11-25"},
}

// RetiredList 退役清单的一份副本（调用方随便改）。
func RetiredList() []RetiredCap {
	out := make([]RetiredCap, len(retired))
	copy(out, retired)
	return out
}

// RetiredTable 退役清单的 markdown（`model ls --format md` 与文档共用）。
func RetiredTable() string {
	var b strings.Builder
	b.WriteString("| 通道 | 曾经的开关 | 为什么删 | 删除日期 |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, r := range retired {
		key := r.Key
		if key == "—" {
			key = "—"
		} else {
			key = "`" + key + "`"
		}
		b.WriteString("| " + cell(r.Name) + " | " + key + " | " + cell(r.Why) + " | " + r.When + " |\n")
	}
	return b.String()
}
