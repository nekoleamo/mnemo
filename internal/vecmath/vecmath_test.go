package vecmath

import (
	"errors"
	"math"
	"testing"
)

// TestVecRoundTrip 编解码必须逐位还原：静默截断/丢精度会让余弦完全跑偏。
func TestVecRoundTrip(t *testing.T) {
	in := []float32{0, 1, -1, 0.125, 3.5, math.MaxFloat32, -0.0009765625}
	got, err := DecodeVec(EncodeVec(in), len(in))
	if err != nil {
		t.Fatalf("解码: %v", err)
	}
	if len(got) != len(in) {
		t.Fatalf("长度不符：%d vs %d", len(got), len(in))
	}
	for i := range in {
		if got[i] != in[i] {
			t.Fatalf("第 %d 个元素 %v ≠ %v", i, got[i], in[i])
		}
	}
	if b := EncodeVec(nil); len(b) != 0 {
		t.Fatalf("空向量应编成 0 字节，得到 %d", len(b))
	}
}

// TestDecodeVecLengthMismatch 长度不符必须报错（而不是补零/截断）。
func TestDecodeVecLengthMismatch(t *testing.T) {
	for _, tc := range []struct {
		data []byte
		k    int
	}{
		{[]byte{0, 0, 0, 0}, 2}, // 少了
		{make([]byte, 12), 2},   // 多了
		{[]byte{}, 1},           // 空
	} {
		if _, err := DecodeVec(tc.data, tc.k); err == nil {
			t.Fatalf("%d 字节当 k=%d 应报错", len(tc.data), tc.k)
		}
	}
}

// TestSortScored 降序 + 同分按 id 升序（同一批数据两次排序必须一致，否则结果不可复现）。
func TestSortScored(t *testing.T) {
	s := []Scored{{"b", 0.5}, {"a", 0.5}, {"c", 0.9}, {"d", 0}}
	SortScored(s)
	want := []string{"c", "a", "b", "d"}
	for i, id := range want {
		if s[i].ID != id {
			t.Fatalf("第 %d 个应是 %s，得到 %v", i, id, s)
		}
	}
	first := make([]Scored, len(s))
	copy(first, s)
	SortScored(s)
	for i := range first {
		if first[i] != s[i] {
			t.Fatalf("排序不稳定：%v vs %v", first, s)
		}
	}
	SortScored(nil) // 不该 panic
}

// TestErrNoModelSentinel 调用方靠 errors.Is 判断降级，不能是临时错误。
func TestErrNoModelSentinel(t *testing.T) {
	if !errors.Is(ErrNoModel, ErrNoModel) || ErrNoModel.Error() == "" {
		t.Fatal("ErrNoModel 应是可比较的哨兵错误")
	}
}
