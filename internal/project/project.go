// Package project 把"任意路径 / claude 压平路径 / 空值"规范成项目短名。
//
// 为什么要有这个包（这是一次一致性修复，不是工具函数集合）：同一个概念原来有三份实现，
// 输出互不相同 —— cmd 侧给模板问用、retrieve 侧给页聚类用、expose 侧给 MCP 的笔记偏向用。
// 三份算出的键不一致，`notes.project` 与 `pages.project` 就对不上，
// 「同项目笔记降权」（MNEMO_NOTE_OFFPROJECT）会静默不生效。
//
// 契约（唯一）：
//   - 空值 / 纯空白 → ""（调用方自己决定当不当 "*"）
//   - 家目录（或其 basename，某些 harness 只存用户名）→ "*"（= 没有项目维度）
//   - claude 的 projects 目录名（压平成 -Users-x-...-mnemo）→ 最后两段（Working-mnemo）
//   - 其余 → 最后一段（大小写保持原样：仓库名本身就带大小写）
//
// 分隔符两种都吃（`/` 与 `\`）：pi 在 Windows 上把 `C:\...` 写进库，同一条库随后可能被 mac 侧读。
package project

import (
	"os"
	"strings"
)

// All 表示"没有项目维度"（全局）。
const All = "*"

// Normalize 规范化项目名。
func Normalize(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	// 统一分隔符后再做所有判断：Windows 路径在 mac 侧读、mac 路径在 Windows 侧读都成立。
	q := strings.TrimRight(strings.ReplaceAll(p, `\`, "/"), "/")
	if q == "" {
		return ""
	}
	if q == All {
		return All
	}
	if isHome(q) {
		return All
	}
	// claude 的 projects 目录名是压平路径：-Users-x-Documents-Working-mnemo
	if strings.HasPrefix(q, "-") && strings.Count(q, "-") >= 3 {
		parts := strings.Split(strings.Trim(q, "-"), "-")
		if len(parts) >= 2 {
			return strings.Join(parts[len(parts)-2:], "-")
		}
	}
	if i := strings.LastIndexByte(q, '/'); i >= 0 {
		return q[i+1:]
	}
	return q
}

// isHome 判断是否家目录本身（含"只有用户名"这种 harness 只存相对信息的写法）。
func isHome(q string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	h := strings.TrimRight(strings.ReplaceAll(home, `\`, "/"), "/")
	if q == h {
		return true
	}
	if i := strings.LastIndexByte(h, '/'); i >= 0 {
		return q == h[i+1:]
	}
	return false
}
