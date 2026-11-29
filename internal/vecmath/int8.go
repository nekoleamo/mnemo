package vecmath

import (
	"encoding/binary"
	"fmt"
	"math"
)

// int8 量化（A2，2026-11-29）：文档段向量的存储形态。
//
// 为什么不用 float32：5810 段 × 1024 维 × 4 字节 = 23.8 MB，进程内再加上 Go 的切片开销
// ≈ 40 MB，正好顶穿 96 MiB 堆上限（方案 §2.3）。int8 + 每向量一个 scale 是 1/4 体积，
// 而余弦只用来**取 top20**（排序主力仍是 FTS/角色权重），量化误差在这里不构成问题
// （每分量相对误差 ≤ 1/254 ≈ 0.4%，实测归一化后余弦偏差 < 2%，见 TestDocVectorInt8RoundTrip）。
//
// 存储布局：`[4 字节 float32 scale（小端）][dim 字节 int8]`，长度 = dim + 4。
// 用前缀而不是再加一列/一张表：`embeddings` 表是 v0.1.0 就有的骨架，schema 注释已写明
// "float32[] 或 int8[]"；加列要新开一次迁移，而 A2 明确要求"不要新表"。

// QuantizeInt8 把向量压成 int8 + 一个 scale（scale = 最大绝对值 / 127）。
//
// 空向量/全零向量返回全零 quant 与 scale=0（解码侧按 scale=0 当"无方向"，余弦记 0），
// 不报错 —— embedding 服务偶尔会返回零向量，那不是致命错误。
func QuantizeInt8(v []float32) ([]int8, float32) {
	q := make([]int8, len(v))
	maxAbs := 0.0
	for _, f := range v {
		if a := math.Abs(float64(f)); a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs == 0 || len(v) == 0 {
		return q, 0
	}
	scale := float32(maxAbs / 127.0)
	for i, f := range v {
		x := math.Round(float64(f) / float64(scale))
		if x > 127 {
			x = 127
		} else if x < -127 {
			x = -127
		}
		q[i] = int8(x)
	}
	return q, scale
}

// EncodeInt8Vec int8 + scale → 字节（4 字节 scale 前缀 + dim 字节）。
func EncodeInt8Vec(q []int8, scale float32) []byte {
	buf := make([]byte, 4+len(q))
	binary.LittleEndian.PutUint32(buf[:4], math.Float32bits(scale))
	for i, x := range q {
		buf[4+i] = byte(x)
	}
	return buf
}

// DecodeInt8Vec 字节 → int8 + scale。长度不足 5 字节一律报错（静默当空向量会让余弦全错）。
func DecodeInt8Vec(b []byte) ([]int8, float32, error) {
	if len(b) < 5 {
		return nil, 0, fmt.Errorf("int8 向量至少 5 字节（4 字节 scale + ≥1 维），得到 %d", len(b))
	}
	scale := math.Float32frombits(binary.LittleEndian.Uint32(b[:4]))
	q := make([]int8, len(b)-4)
	for i := range q {
		q[i] = int8(b[4+i])
	}
	return q, scale, nil
}
