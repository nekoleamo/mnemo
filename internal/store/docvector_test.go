package store

import (
	"fmt"
	"runtime"
	"testing"
)

// TestDocVectorMemoryFootprint 文档段向量的**存储与常驻**都得是 int8 量级（方案 §4.3 的堆守门）。
//
// 为什么要有这条：换成 float32 一切照跑、用例照绿、分数还更准一点 —— 只是 5810 段变成 23.5 MB，
// 加上 Go 的切片开销正好顶穿 96 MiB 堆上限，而那会表现为"mnemo 偶尔 OOM"，
// 没人会联想到"不过是向量精度"。
//
// 判据（可手算）：int8 的常驻 ≈ 段数×(维+4)，float32 会是它的 4 倍。这里卡在 2.5 倍 ——
// 既能容忍 per-row 切片头这类固定开销，又能把"偷偷改成 float32"抓出来。
func TestDocVectorMemoryFootprint(t *testing.T) {
	db, err := Open(t.TempDir() + "/mem.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const (
		n   = 2000
		dim = 1024
	)
	chunks := make([]DocChunk, 0, n)
	for i := 0; i < n; i++ {
		chunks = append(chunks, DocChunk{LineFrom: i + 1, LineTo: i + 1, Text: fmt.Sprintf("段 %d 的内容很短。", i)})
	}
	if _, err := db.ReplaceDoc(Doc{Root: "/r", Rel: "a.md", Lang: "md", Bytes: 1024, MTime: 1}, chunks); err != nil {
		t.Fatal(err)
	}
	list, err := db.DocChunksOfDoc(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != n {
		t.Fatalf("造了 %d 段（实际 %d）", n, len(list))
	}
	rows := make([]DocVectorRow, 0, n)
	for i, c := range list {
		vec := make([]int8, dim)
		for d := range vec {
			vec[d] = int8((i + d) % 100)
		}
		rows = append(rows, DocVectorRow{ChunkID: c.ID, Vec: vec, Scale: 0.001})
	}
	if err := db.SaveDocVectors("mem-1024", rows, false); err != nil {
		t.Fatal(err)
	}

	// 存储侧：每段 dim+4 字节（int8 + scale 前缀），不是 4×dim
	var blobBytes int64
	if err := db.R().QueryRow(`SELECT COALESCE(SUM(LENGTH(vec)),0) FROM embeddings WHERE chunk_kind='doc'`).
		Scan(&blobBytes); err != nil {
		t.Fatal(err)
	}
	if want := int64(n) * (dim + 4); blobBytes != want {
		t.Fatalf("存储 %d 字节，期望 %d（int8+scale）；float32 会是 %d", blobBytes, want, int64(n)*dim*4)
	}

	// 常驻侧：载入 + 全扫后的堆增量
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	set, err := db.LoadDocVectors("mem-1024")
	if err != nil {
		t.Fatal(err)
	}
	q := make([]float32, dim)
	for i := range q {
		q[i] = 0.03
	}
	// perDoc=0：这里考的是全扫的内存与耗时，不是"每份文件限几条"（那段在 docs 包有用例）
	if hits := set.TopChunks(q, 0, 20, 0); len(hits) != 20 {
		t.Fatalf("全扫应给出 20 条，得到 %d", len(hits))
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	grew := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if grew < 0 {
		grew = 0
	}
	budget := int64(float64(n*(dim+4)) * 2.5)
	if grew > budget {
		t.Fatalf("常驻增长 %d 字节，超过 int8 的 2.5 倍预算 %d（改成 float32 了吗？）", grew, budget)
	}
	// 引用住 set，避免被提前回收导致上面的测量失真（也是"这段数据要活到查询结束"的语义）
	if set.N() != n {
		t.Fatalf("载入 %d 段（期望 %d）", set.N(), n)
	}
}

// TestPruneAndCoverageIgnoreOrphans 删段之后的孤儿向量不许让覆盖率撒谎（>100%）。
//
// 这个数的用途是"要不要重建"，一旦报成 5810/5808，人就再也信不过它了。
func TestPruneAndCoverageIgnoreOrphans(t *testing.T) {
	db, err := Open(t.TempDir() + "/o.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ReplaceDoc(Doc{Root: "/r", Rel: "a.md", Lang: "md", Bytes: 10, MTime: 1},
		[]DocChunk{{LineFrom: 1, LineTo: 1, Text: "一"}, {LineFrom: 2, LineTo: 2, Text: "二"}}); err != nil {
		t.Fatal(err)
	}
	chunks, err := db.DocChunksOfDoc(1)
	if err != nil {
		t.Fatal(err)
	}
	rows := []DocVectorRow{}
	for _, c := range chunks {
		rows = append(rows, DocVectorRow{ChunkID: c.ID, Vec: []int8{1, 2, 3, 4}, Scale: 0.01})
	}
	if err := db.SaveDocVectors("m", rows, false); err != nil {
		t.Fatal(err)
	}
	// 摘掉这棵树：段没了，向量还在
	if _, _, err := db.DeleteDocRoot("/r"); err != nil {
		t.Fatal(err)
	}
	with, total, err := db.DocVectorCoverage("m")
	if err != nil {
		t.Fatal(err)
	}
	if with != 0 || total != 0 {
		t.Fatalf("段删光后应当 0/0（JOIN 过滤孤儿），得到 %d/%d", with, total)
	}
	n, err := db.PruneDocVectors()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应当清掉 2 条孤儿向量，得到 %d", n)
	}
}
