package vecmath

import (
	"math"
	"testing"
)

// TestInt8RoundTrip 量化必须可还原到 2% 以内（方案 §6：`TestDocVectorInt8RoundTrip`）。
//
// 为什么要定 2%：int8 + 每向量 scale 的舍入误差上界是 1/254 ≈ 0.4%，而余弦里
// scale 约掉之后只剩舍入 —— 实测 < 0.1%。2% 是"再差就是写错了"的门槛，
// 不是"刚好过"的调参位。
func TestInt8RoundTrip(t *testing.T) {
	v := []float32{0.1, -0.3, 0.05, 0.8, -0.42, 0.0, 0.17, -0.09}
	q, scale := QuantizeInt8(v)
	blob := EncodeInt8Vec(q, scale)
	back, gotScale, err := DecodeInt8Vec(blob)
	if err != nil {
		t.Fatal(err)
	}
	if gotScale != scale {
		t.Fatalf("scale 还原 %v ≠ %v", gotScale, scale)
	}
	if len(back) != len(v) {
		t.Fatalf("维度 %d ≠ %d", len(back), len(v))
	}
	// 余弦（scale 约掉，只剩舍入）
	var dot, na, nb float64
	for i := range v {
		a := float64(v[i])
		b := float64(back[i]) * float64(scale)
		dot += a * b
		na += a * a
		nb += b * b
	}
	cos := dot / (math.Sqrt(na) * math.Sqrt(nb))
	if cos < 0.98 {
		t.Fatalf("还原余弦 %.4f < 0.98（量化误差过大）", cos)
	}
}

func TestQuantizeInt8Zero(t *testing.T) {
	q, scale := QuantizeInt8([]float32{0, 0, 0})
	if scale != 0 {
		t.Fatalf("零向量 scale 应为 0，得到 %v", scale)
	}
	for _, x := range q {
		if x != 0 {
			t.Fatalf("零向量量化出非零值 %d", x)
		}
	}
}

// TestDecodeInt8VecBadLength 静默当空向量会让余弦全错，必须报错。
func TestDecodeInt8VecBadLength(t *testing.T) {
	if _, _, err := DecodeInt8Vec([]byte{1, 2, 3}); err == nil {
		t.Fatal("3 字节应当报错（至少 4 字节 scale + 1 维）")
	}
}
