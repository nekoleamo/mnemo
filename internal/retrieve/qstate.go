package retrieve

// queryState 一次查询自己的中间态：事件级覆盖率、事件数、向量余弦。
//
// ⚠ 这三个 map **绝不能挂在 Recaller 上**。Recaller 在 MCP 服务里被**并发**复用
// （`internal/expose` 的 `TestCallConcurrent` 就是并发调 Call），挂在字段上有两个后果：
//  1. 语义：查询 A 的覆盖率/余弦被查询 B 读到 —— 就是 2026-12-05 两次修掉的"串味"；
//  2. 运行时：两个 goroutine 同时写同一个 map → `fatal error: concurrent map writes`，
//     进程直接崩（2026-12-06 v0.5.0 的 CI 上抓到：macos 过、ubuntu 挂在 internal/expose）。
//
// 所以它随查询走：`Recall` 里 new 一个，一层层往下传。旁路调用（离线归因 `Coverage`、
// 覆盖度 lane、覆盖打分）不关心这些信号，传 nil 即可 —— nil 时按"空状态"读。
type queryState struct {
	evCovMax  map[string]float64 // 会话 → 单条事件内的最大实词覆盖
	evCovWMax map[string]float64 // 会话 → 单条事件内的最大**加权**实词覆盖（词频闸门）
	evCount   map[string]int     // 会话 → 事件数（长度归一用）
	vecSims   map[string]float64 // 会话 → 向量路给出的余弦
}

func newQueryState() *queryState {
	return &queryState{
		evCovMax:  map[string]float64{},
		evCovWMax: map[string]float64{},
		evCount:   map[string]int{},
		vecSims:   map[string]float64{},
	}
}

// 下面三个是"可空"读：qs == nil 时返回零值（旁路调用不必为了读一个数去构造状态）。

func (q *queryState) covMax(sid string) float64 {
	if q == nil {
		return 0
	}
	return q.evCovMax[sid]
}

// covWMax 同 covMax，但是按词权（词频闸门）加权的事件级覆盖。
func (q *queryState) covWMax(sid string) float64 {
	if q == nil {
		return 0
	}
	return q.evCovWMax[sid]
}

func (q *queryState) eventCount(sid string) int {
	if q == nil {
		return 0
	}
	return q.evCount[sid]
}

func (q *queryState) vecSim(sid string) float64 {
	if q == nil {
		return 0
	}
	return q.vecSims[sid]
}
