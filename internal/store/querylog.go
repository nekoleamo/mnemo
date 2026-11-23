package store

import "strings"

// QueryLogRow 一条召回记账（可解释性数据源：为什么召回这条、花了多少字节）。
type QueryLogRow struct {
	Mode      string
	Q         string
	Project   string
	ResultN   int
	Bytes     int
	LatencyMS int
	ScoreJSON string // 各路候选数与 RRF 名次快照
	PickedIDs string // 命中的 event id（逗号分隔）
}

// LogQuery 写入 query_log。失败只返回错误，不打断召回主流程（调用方自行忽略）。
//
// 只读连接上是一次空操作：inject 每轮都会调到这里，而它恰恰是"不要付写入代价"的那个入口。
func (d *DB) LogQuery(r QueryLogRow) error {
	if d.w == nil {
		return ErrReadOnly
	}
	_, err := d.w.Exec(`INSERT INTO query_log(ts, mode, q, project, result_n, bytes, latency_ms, score_json, picked_ids)
		VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9)`,
		NowMS(), r.Mode, r.Q, nullIfEmpty(r.Project), r.ResultN, r.Bytes, r.LatencyMS,
		nullIfEmpty(r.ScoreJSON), nullIfEmpty(r.PickedIDs))
	return err
}

// RecentQueries 最近 N 条召回记账（dual report 与 GUI 分解视图都用它）。
func (d *DB) RecentQueries(n int) ([]QueryLogRow, error) {
	rows, err := d.r[0].Query(`SELECT mode, COALESCE(q,''), COALESCE(project,''), COALESCE(result_n,0),
		COALESCE(bytes,0), COALESCE(latency_ms,0) FROM query_log ORDER BY id DESC LIMIT ?1`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueryLogRow
	for rows.Next() {
		var r QueryLogRow
		if err := rows.Scan(&r.Mode, &r.Q, &r.Project, &r.ResultN, &r.Bytes, &r.LatencyMS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PurgeQueries 按**整串精确匹配**删 query_log 行（评测查询清场用）。
//
// 为什么是精确匹配而不是前缀/模糊：评测题是机器造的整句，用户几乎不可能手打同一整句；
// 而模糊匹配会误删真实查询 —— 弄脏反馈比留几行脏数据严重。
//
// 分批（每批 400 个参数）：SQLite 的变量上限默认 999，评测集上百上千条会直接爆。
func (d *DB) PurgeQueries(qs []string, dry bool) (int, error) {
	if len(qs) == 0 {
		return 0, nil
	}
	const batch = 400
	total := 0
	for i := 0; i < len(qs); i += batch {
		j := i + batch
		if j > len(qs) {
			j = len(qs)
		}
		chunk := qs[i:j]
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for k, q := range chunk {
			ph[k] = "?"
			args[k] = q
		}
		in := "(" + strings.Join(ph, ",") + ")"
		if dry {
			var n int
			if err := d.r[0].QueryRow(`SELECT COUNT(*) FROM query_log WHERE q IN `+in, args...).Scan(&n); err != nil {
				return total, err
			}
			total += n
			continue
		}
		if d.w == nil {
			return total, ErrReadOnly
		}
		res, err := d.w.Exec(`DELETE FROM query_log WHERE q IN `+in, args...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	return total, nil
}
