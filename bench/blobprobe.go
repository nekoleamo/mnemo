//go:build ignore

// blobprobe 量「让 event_blobs 里的全文可搜索」的代价：体积 + 延迟 + 收益。
//
// 这是**测量工具**，不在生产路径上（build tag ignore，只有 `go run bench/blobprobe.go` 会编译）。
// 结论写在 docs/bench-tuning.md §19。跑法（务必指定一份**库的拷贝**，它会往里建临时表）：
//
//	cp mnemo.db /tmp/blobprobe/mnemo.db
//	go run bench/blobprobe.go -db /tmp/blobprobe/mnemo.db
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"

	"github.com/nekoleamo/mnemo/internal/store"
)

type blob struct {
	id    int64
	codec string
	data  []byte
}

func main() {
	dbPath := flag.String("db", "/tmp/blobprobe/mnemo.db", "库的**拷贝**（会建临时表）")
	runs := flag.Int("runs", 10, "每个 query 重复次数（报 p50）")
	flag.Parse()

	db, err := sql.Open("sqlite", *dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		panic(err)
	}
	defer db.Close()

	size := func() int64 {
		var page, pageSize int64
		_ = db.QueryRow(`PRAGMA page_count`).Scan(&page)
		_ = db.QueryRow(`PRAGMA page_size`).Scan(&pageSize)
		return page * pageSize
	}
	// 先清掉上一轮建的临时表（重跑不用重新拷库）
	for _, t := range []string{"probe_big", "probe_word", "probe_trgm"} {
		_, _ = db.Exec(`DROP TABLE IF EXISTS ` + t)
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		fmt.Println("vacuum:", err)
	}
	before := size()
	fmt.Printf("库: %s  起始 %.0f MB\n", *dbPath, float64(before)/(1<<20))

	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		panic(err)
	}

	rows, err := db.Query(`SELECT event_id, codec, data FROM event_blobs`)
	if err != nil {
		panic(err)
	}
	var blobs []blob
	var compBytes, rawBytes int64
	for rows.Next() {
		var b blob
		if err := rows.Scan(&b.id, &b.codec, &b.data); err != nil {
			panic(err)
		}
		compBytes += int64(len(b.data))
		if b.codec == "zstd" {
			raw, err := dec.DecodeAll(b.data, nil)
			if err != nil {
				panic(err)
			}
			rawBytes += int64(len(raw))
		} else {
			rawBytes += int64(len(b.data))
		}
		blobs = append(blobs, b)
	}
	rows.Close()
	fmt.Printf("外置 %d 条：压缩 %.1f MB → 解压 %.1f MB\n",
		len(blobs), float64(compBytes)/(1<<20), float64(rawBytes)/(1<<20))

	t0 := time.Now()
	for _, b := range blobs {
		if b.codec == "zstd" {
			if _, err := dec.DecodeAll(b.data, nil); err != nil {
				panic(err)
			}
		}
	}
	fmt.Printf("全量解压一遍（单线程）：%d ms\n", time.Since(t0).Milliseconds())

	textOf := func(b blob) string {
		if b.codec == "zstd" {
			raw, err := dec.DecodeAll(b.data, nil)
			if err != nil {
				panic(err)
			}
			return string(raw)
		}
		return string(b.data)
	}

	// 逐个变体单独建表、单独量体积增量（互不叠加）
	buildOne := func(name, ddl, col, expr string) {
		base := size()
		_, _ = db.Exec(`DROP TABLE IF EXISTS ` + name)
		if _, err := db.Exec(ddl); err != nil {
			panic(err)
		}
		t := time.Now()
		tx, err := db.Begin()
		if err != nil {
			panic(err)
		}
		ins, err := tx.Prepare(`INSERT INTO ` + name + `(rowid, ` + col + `) VALUES (?,?)`)
		if err != nil {
			panic(err)
		}
		var n, skipped int
		for _, b := range blobs {
			txt := textOf(b)
			val := txt
			if expr == "bigram" {
				val = store.Bigrams(store.Normalize(txt))
			}
			if strings.TrimSpace(val) == "" {
				skipped++
				continue
			}
			if _, err := ins.Exec(b.id, val); err != nil {
				panic(err)
			}
			n++
		}
		ins.Close()
		if err := tx.Commit(); err != nil {
			panic(err)
		}
		fmt.Printf("  %-12s %d 行（跳过 %d）：建 %d ms，体积 +%.0f MB\n",
			name, n, skipped, time.Since(t).Milliseconds(), float64(size()-base)/(1<<20))
	}

	buildOne("probe_big", `CREATE VIRTUAL TABLE probe_big USING fts5(big, tokenize="unicode61 remove_diacritics 0")`, "big", "bigram")
	buildOne("probe_word", `CREATE VIRTUAL TABLE probe_word USING fts5(txt, tokenize="unicode61 remove_diacritics 2")`, "txt", "raw")
	buildOne("probe_trgm", `CREATE VIRTUAL TABLE probe_trgm USING fts5(txt, tokenize="trigram")`, "txt", "raw")

	// 查询延迟
	type q struct{ name, sql, arg string }
	queries := []q{
		{"报错原文 word", `SELECT COUNT(*) FROM probe_word WHERE probe_word MATCH ?`, `"timed out after 600 seconds"`},
		{"报错原文 trigram", `SELECT COUNT(*) FROM probe_trgm WHERE probe_trgm MATCH ?`, `"proxy must be a valid proxy URL"`},
		{"英文标识符 word", `SELECT COUNT(*) FROM probe_word WHERE probe_word MATCH ?`, `"MISSING_EXPORT"`},
		{"中文两字 bigram", `SELECT COUNT(*) FROM probe_big WHERE probe_big MATCH ?`, `"沙箱"`},
		{"中文句子 bigram", `SELECT COUNT(*) FROM probe_big WHERE probe_big MATCH ?`, `"构建 脚本 失败"`},
		{"中文子串 trigram", `SELECT COUNT(*) FROM probe_trgm WHERE probe_trgm MATCH ?`, `"沙箱执行"`},
	}
	fmt.Println("查询延迟（MATCH + COUNT）：")
	for _, qq := range queries {
		var lats []int64
		hitRows := 0
		for i := 0; i < *runs; i++ {
			t := time.Now()
			var n int
			if err := db.QueryRow(qq.sql, qq.arg).Scan(&n); err != nil {
				fmt.Printf("  %-22s ERR %v\n", qq.name, err)
				lats = nil
				break
			}
			hitRows = n
			lats = append(lats, time.Since(t).Microseconds())
		}
		if len(lats) == 0 {
			continue
		}
		sort.Slice(lats, func(a, b int) bool { return lats[a] < lats[b] })
		fmt.Printf("  %-22s 命中 %6d 行  p50 %.1f ms\n", qq.name, hitRows, float64(lats[len(lats)/2])/1000)
	}

	// 变体 3：按需解压扫描（不建索引，兜底路径）
	sessionOf := map[int64]string{}
	r2, err := db.Query(`SELECT id, session_id FROM events`)
	if err != nil {
		panic(err)
	}
	for r2.Next() {
		var id int64
		var sid string
		_ = r2.Scan(&id, &sid)
		sessionOf[id] = sid
	}
	r2.Close()
	fmt.Println("按需解压扫描（一遍全库 + strings.Contains）：")
	for _, needle := range []string{"Command timed out after 600 seconds", "proxy must be a valid proxy URL", "沙箱"} {
		t := time.Now()
		seen := map[string]bool{}
		for _, b := range blobs {
			if strings.Contains(textOf(b), needle) {
				if sid := sessionOf[b.id]; !seen[sid] {
					seen[sid] = true
				}
			}
		}
		fmt.Printf("  %-40s 命中 %d 个会话  扫描 %d ms\n", needle, len(seen), time.Since(t).Milliseconds())
	}

	after := size()
	fmt.Printf("\n体积：起始 %.0f MB → 三张表都建好后 %.0f MB（+%.0f MB）\n",
		float64(before)/(1<<20), float64(after)/(1<<20), float64(after-before)/(1<<20))
}
