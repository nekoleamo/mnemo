package retrieve

import (
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestWeightsPriority 权重取值三级优先：环境变量（临时覆盖）> 库内（校准产物）> 代码默认。
//
// 守的是"校准真的生效"：只写环境变量的校准对 MCP 进程完全无效（它拿不到用户的 shell），
// 所以库内权重必须能被召回路径读到；而临时覆盖仍要能压过它（扫参时不用改库）。
func TestWeightsPriority(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 没有库内权重 → 代码默认
	LoadWeights(db)
	if got := envFloat("MNEMO_PRIOR_NOTE", 0.4); got != 0.4 {
		t.Fatalf("没有库内权重时应取默认 0.4，得到 %v", got)
	}

	// 写库 → 读到库内值
	if err := db.SetWeights(map[string]float64{"MNEMO_PRIOR_NOTE": 0.55, "MNEMO_VECTOR_WEAK": 12}); err != nil {
		t.Fatal(err)
	}
	LoadWeights(db)
	if got := envFloat("MNEMO_PRIOR_NOTE", 0.4); got != 0.55 {
		t.Fatalf("应从库内读 0.55，得到 %v", got)
	}
	if got := envInt("MNEMO_VECTOR_WEAK", 20); got != 12 {
		t.Fatalf("整数键也应生效，得到 %v", got)
	}

	// 环境变量压过库内
	t.Setenv("MNEMO_PRIOR_NOTE", "0.1")
	if got := envFloat("MNEMO_PRIOR_NOTE", 0.4); got != 0.1 {
		t.Fatalf("环境变量应压过库内权重，得到 %v", got)
	}

	// 清空 → 回到默认（环境变量先清掉，否则它仍然赢）
	t.Setenv("MNEMO_PRIOR_NOTE", "")
	if err := db.ClearWeights(); err != nil {
		t.Fatal(err)
	}
	LoadWeights(db)
	if got := envFloat("MNEMO_PRIOR_NOTE", 0.4); got != 0.4 {
		t.Fatalf("清空后应回默认，得到 %v", got)
	}
	// 别的库没权重时不能沿用上一个库的快照
	db2, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got := envFloat("MNEMO_PRIOR_NOTE", 0.4); got != 0.4 {
		t.Fatalf("新库应清空旧快照，得到 %v", got)
	}
}
