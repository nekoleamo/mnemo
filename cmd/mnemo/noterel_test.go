package main

import "testing"

// parseNoteRelArgs 解析 `--rel`。写一条错类型的边比不写更糟 ——
// 它会在 `note rels` 里看起来像定论，下游（召回加成、失效传播）都会当真，
// 所以类型校验必须在命令入口就生效。
func TestParseNoteRelArgs(t *testing.T) {
	ok, err := parseNoteRelArgs([]string{"supersedes:37", "depends_on=12", "related->5"})
	if err != nil {
		t.Fatalf("三种写法都该认：%v", err)
	}
	want := []relArg{{"supersedes", 37}, {"depends_on", 12}, {"related", 5}}
	if len(ok) != len(want) {
		t.Fatalf("解析出 %d 条，期望 %d：%+v", len(ok), len(want), ok)
	}
	for i := range want {
		if ok[i] != want[i] {
			t.Fatalf("第 %d 条 = %+v，期望 %+v", i, ok[i], want[i])
		}
	}

	for _, bad := range []string{
		"supersedes",     // 没有目标
		"supersedes:abc", // id 不是数字
		"supersedes:0",   // id 必须正整数
		"duplicates:3",   // 派生类型不能人声明（见 NoteDeclRelKinds）
		"caused_by:3",    // 实体级的老类型也不收
		"depends_on:",    // 空目标
	} {
		if _, err := parseNoteRelArgs([]string{bad}); err == nil {
			t.Fatalf("--rel %q 应该报错", bad)
		}
	}

	// 空串/空白当作没给（cobra 的 StringArray 可能带进来）
	if got, err := parseNoteRelArgs([]string{"", "  "}); err != nil || len(got) != 0 {
		t.Fatalf("空白应被忽略：%+v %v", got, err)
	}
}
