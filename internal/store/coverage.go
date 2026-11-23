package store

// 派生层覆盖率（doctor 用它判断"这条路是不是还有数据"）。
//
// 为什么单独一个文件：这几个查询回答的是"派生层覆盖了几个会话、建于何时"，
// 与它们背后的算法（LSA / 模板问 / Doc2Query）无关。以前它们挤在 store/lsa.go 里，
// 于是删掉 LSA 时会连着把模板问与 Doc2Query 的体检一起带走（实测踩到）。

// TemplateCoverage 规则合成问覆盖了多少会话 / 最近一次生成时间。
func (d *DB) TemplateCoverage() (sessions int, builtAt int64, err error) {
	return d.QueryCoverage("template")
}

// QueryCoverage 某一类合成问（template / doc2query）覆盖了多少会话 / 最近一次生成时间。
// Doc2Query 是离线生成后 import 进来的，重建库不会重算 —— doctor 靠这个读数发现"它没了"。
func (d *DB) QueryCoverage(source string) (sessions int, builtAt int64, err error) {
	err = d.R().QueryRow(`SELECT COUNT(DISTINCT session_id), COALESCE(MAX(created_at),0)
		FROM session_queries WHERE source = ?1`, source).Scan(&sessions, &builtAt)
	return sessions, builtAt, err
}
