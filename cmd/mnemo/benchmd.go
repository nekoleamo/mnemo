package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// benchEvidence 本机 `bench eval --save` 跑过的成绩（按集名前缀，取每档最新一次）。
//
// 用途：`mnemo model ls --format md --from-bench` 把能力表的"实测"列换成**这台机器上**的数字。
// 为什么需要：能力表里的 Evidence 是当时那次实验的快照，跟本机现状对不上时，
// 看文档的人会拿旧数做决策（这正是 P6 要解决的问题，只是方向反过来了 ——
// 这次是"文档固定、本机能变"，所以给一个显式的开关，而不是悄悄替换）。
func benchEvidence(db *store.DB) (func(key string) *tier.Evidence, error) {
	rows, err := db.R().Query(`SELECT set_path, tier, COALESCE(n,0), COALESCE(hit1,0), COALESCE(hit3,0),
		COALESCE(hit8,0), created_at FROM bench_results ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rec struct {
		at         int64
		n          int
		h1, h3, h8 int
	}
	bySet := map[string]map[string]rec{} // 集名 → 档位 → 最新一条
	for rows.Next() {
		var p, t string
		var r rec
		if err := rows.Scan(&p, &t, &r.n, &r.h1, &r.h3, &r.h8, &r.at); err != nil {
			return nil, err
		}
		// 集名统一去掉 .jsonl：Evidence 里存的是 "paraphrase-60"，库里存的是文件名
		set := strings.TrimSuffix(filepath.Base(p), ".jsonl")
		if bySet[set] == nil {
			bySet[set] = map[string]rec{}
		}
		if prev, ok := bySet[set][t]; !ok || r.at >= prev.at {
			bySet[set][t] = r
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(bySet) == 0 {
		return nil, fmt.Errorf("库里没有 bench 成绩（跑一次 mnemo bench eval --save）")
	}
	return func(key string) *tier.Evidence {
		c, ok := tier.Lookup(key)
		if !ok || c.Evidence.Set == "" {
			return nil
		}
		hit, ok := bySet[strings.TrimSuffix(filepath.Base(c.Evidence.Set), ".jsonl")]
		if !ok {
			return nil
		}
		ev := c.Evidence
		ev.Date = ""
		triple := func(r rec) string { return fmt.Sprintf("%d/%d/%d", r.h1, r.h3, r.h8) }
		if r, ok := hit["base"]; ok {
			ev.Base, ev.N = triple(r), r.n
			ev.Date = time.UnixMilli(r.at).Format("2006-01-02")
		}
		ev.Pro = ""
		if r, ok := hit["pro"]; ok {
			ev.Pro = triple(r)
			if ev.Date == "" {
				ev.Date = time.UnixMilli(r.at).Format("2006-01-02")
			}
		}
		if ev.Base == "" && ev.Pro == "" {
			return nil
		}
		return &ev
	}, nil
}
