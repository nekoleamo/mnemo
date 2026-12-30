package main

// jsonSlice 把 nil 切片归一为空切片：JSON 输出里空结果必须是 [] 而不是 null
// （GUI 与脚本都按数组解析，null 会炸）。
//
// 约束：本包**新增**的 `--json` 数组出口都过它；早期出口尚有条目未统一，
// 不要以为全包已经全部接上了（2026-12-30 审查：注释曾写成「所有 --json 出口都走它」，
// 与实现不符）。
func jsonSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
