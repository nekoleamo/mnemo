package store

import "testing"

// BenchmarkTopSessions 向量路的排序热路径（每次 pro 档召回都会走一次）。
// 500 个会话 / 3 段 / 64 维：形状与"几千会话"同阶，改余弦实现时看这里的 ns/op。
func BenchmarkTopSessions(b *testing.B) {
	const n, k, segs = 500, 64, 3
	set := &VectorSet{K: k}
	for i := 0; i < n; i++ {
		for s := 0; s < segs; s++ {
			v := make([]float32, k)
			for j := range v {
				v[j] = float32(((i*s+1)%17)+j) / 17.0
			}
			set.IDs = append(set.IDs, "s"+itoa(i))
			set.Segs = append(set.Segs, []string{"title", "ask", "answer"}[s])
			set.Vecs = append(set.Vecs, v...)
		}
	}
	q := make([]float32, k)
	for j := range q {
		q[j] = 1.0 / float32(j+1)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = set.TopSessions(q, 0.35, 40)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var d []byte
	for ; i > 0; i /= 10 {
		d = append([]byte{byte('0' + i%10)}, d...)
	}
	return string(d)
}
