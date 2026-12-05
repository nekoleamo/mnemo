package store

// 待裁决的相反结论（`note conflicts` 的数据源）。
//
// 与 notedecl.go 里的 NoteConflicts（进注入用、只认 declared 边）分工不同：
//
//	NoteConflicts  → 召回/注入时把"人声明过相反"的对端一并给模型看（正确性，默认开）
//	PendingConflicts → **给人看的裁决清单**：把 judged（模型判）与 declared（人声明）都列出来，
//	                  带上谁更新、谁核验过，让人决定该取代哪一条
//
// 为什么要单独有它：`note links --judge` 是模型离线判的，judged 边默认不进注入（怕误判），
// 于是"判出来之后"就没人看见了 —— 两条相反的结论继续以 accepted 同时参与召回。
// 判边与裁边之间缺的就是这张清单。

// PendingConflict 一对还都活着的相反结论。
type PendingConflict struct {
	Src          int64  `json:"src"`
	Dst          int64  `json:"dst"`
	SrcText      string `json:"src_text"`
	DstText      string `json:"dst_text"`
	SrcProject   string `json:"src_project"`
	DstProject   string `json:"dst_project"`
	SrcUpdatedAt int64  `json:"src_updated_at"`
	DstUpdatedAt int64  `json:"dst_updated_at"`
	SrcVerified  bool   `json:"src_verified"`
	DstVerified  bool   `json:"dst_verified"`
	Origin       string `json:"origin"` // judged（模型判）| declared（人声明）
	Evidence     string `json:"evidence,omitempty"`
}

// PendingConflicts 待裁决的相反结论（stale=0，且两端都还在召回池里）。
//
// 已经被 rejected/superseded 的那一端不算"待裁决"：这条边只剩历史价值（`note rels` 里看）。
func (d *DB) PendingConflicts(limit int) ([]PendingConflict, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.r[0].Query(`SELECT l.src, l.dst, l.origin, COALESCE(l.evidence,''),
		COALESCE(a.text,''), COALESCE(b.text,''), COALESCE(a.project,''), COALESCE(b.project,''),
		COALESCE(a.updated_at,0), COALESCE(b.updated_at,0),
		COALESCE(a.verified_at,0), COALESCE(b.verified_at,0)
		FROM note_links l
		JOIN notes a ON a.id = l.src
		JOIN notes b ON b.id = l.dst
		WHERE l.kind = 'contradicts' AND l.stale = 0
		  AND a.state IN ('accepted','provisional') AND b.state IN ('accepted','provisional')
		ORDER BY l.built_at DESC LIMIT ?1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingConflict
	for rows.Next() {
		var c PendingConflict
		var av, bv int64
		if err := rows.Scan(&c.Src, &c.Dst, &c.Origin, &c.Evidence, &c.SrcText, &c.DstText,
			&c.SrcProject, &c.DstProject, &c.SrcUpdatedAt, &c.DstUpdatedAt, &av, &bv); err != nil {
			return nil, err
		}
		c.SrcVerified, c.DstVerified = av > 0, bv > 0
		out = append(out, c)
	}
	return out, rows.Err()
}
