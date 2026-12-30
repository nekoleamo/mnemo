package main

// jsonSlice 把 nil 切片归一为空切片：JSON 输出里空结果必须是 [] 而不是 null
// （GUI 与脚本都按数组解析，null 会炸）。所有 `--json` 出口编码前都过它，
// 免得每处各写一遍 `if x == nil { x = []T{} }`、漏一处就破契约。
func jsonSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
