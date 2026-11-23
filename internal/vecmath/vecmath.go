// Package vecmath 向量的存储编解码与相似度排序。
//
// 为什么单独一个包：这些是"会话向量"（pro 档 embedding）与任何 SVD/降维无关的
// 基础设施。以前它和 LSA 的截断 SVD 混在一个包里，于是删掉 LSA（2026-11-25，
// 唯一消费者是页聚类，实测净收益为零）时会连着把向量编解码一起带走。
package vecmath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Scored 一个带分数的候选（召回与聚类共用）。
type Scored struct {
	ID    string
	Score float64
}

// ErrNoModel 库里没有该模型的数据（调用方据此降级，别当致命错误）。
var ErrNoModel = errors.New("库里没有向量数据（pro 档 embedding 未构建）")

// EncodeVec float32 切片 → 小端字节（SQLite 没有 float32 数组类型）。
func EncodeVec(v []float32) []byte {
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

// DecodeVec 小端字节 → float32 切片。长度不符要报错：静默截断会让余弦完全跑偏。
func DecodeVec(b []byte, k int) ([]float32, error) {
	if len(b) != 4*k {
		return nil, fmt.Errorf("向量长度不符：%d 字节，期望 %d（k=%d）", len(b), 4*k, k)
	}
	out := make([]float32, k)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out, nil
}

// SortScored 按分数降序、同分按 id 升序（确定性：同一批数据每次排序结果一致）。
func SortScored(s []Scored) {
	sort.SliceStable(s, func(a, b int) bool {
		if s[a].Score != s[b].Score {
			return s[a].Score > s[b].Score
		}
		return s[a].ID < s[b].ID
	})
}
