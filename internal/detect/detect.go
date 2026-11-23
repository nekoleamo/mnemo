// Package detect 探测本机装了哪些 agent harness，以及它们的会话根目录在哪。
//
// 为什么要有这一层：零介入的死点在第一步 —— 只配了 MCP 的用户不会去跑
// `mnemo init --pi-root …`，于是采集源为空、库里永远 0 会话，`status` 只显示
// "库里 0 会话"，而 MCP 召回永远空。把"本机有什么"变成可探测的，是这条链路的前提。
//
// 支持哪些 harness 不再写死在这里：它就是 adapters/sources 的 yaml 清单
// （内置三份 + ~/.mnemo/sources/*.yaml 自定义）。这里只负责「目录存在性」判断。
package detect

import (
	"os"

	"github.com/nekoleamo/mnemo/adapters/sources"
)

// Harness 一个可采集的 harness。
type Harness struct {
	ID    string // 源 id（与 sources.id / --source 对齐）
	Label string // 给人看的名字
	Kind  string // 采集方式：目前只有 jsonl
	Root  string // 默认根目录（绝对路径；解析不到时为空串）
}

// Known 全部支持的 harness（不管目录在不在）。
func Known() []Harness {
	specs := sources.All()
	out := make([]Harness, 0, len(specs))
	for _, s := range specs {
		out = append(out, Harness{ID: s.ID, Label: s.Label, Kind: s.Kind, Root: s.RootDir()})
	}
	return out
}

// Existing 只留根目录真实存在的 harness（新用户往往只用过一个）。
//
// 为什么"目录存在"就够：不存在的目录登记上去 = doctor 里一条永远修不好的
// "源停更"，比不登记更糟（会让人以为装坏了）。
func Existing() []Harness {
	var out []Harness
	for _, h := range Known() {
		if h.Root == "" {
			continue
		}
		if fi, err := os.Stat(h.Root); err != nil || !fi.IsDir() {
			continue
		}
		out = append(out, h)
	}
	return out
}

// Supported 这个源 id 是否有采集声明。
func Supported(id string) bool { return sources.Supported(id) }

// Label 源 id → 给人看的名字（未知则原样返回）。
func Label(id string) string {
	for _, s := range sources.All() {
		if s.ID == id {
			if s.Label != "" {
				return s.Label
			}
			return s.ID
		}
	}
	return id
}

// EnvName 该源的根目录环境变量名（提示用户时用；没配返回空串）。
func EnvName(id string) string {
	for _, s := range sources.All() {
		if s.ID == id {
			return s.Env
		}
	}
	return ""
}
