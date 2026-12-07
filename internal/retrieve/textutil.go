package retrieve

import "unicode/utf8"

// 这里只剩一个真被调用的小工具（runeLen，见 snippet.go 的"够不够长"判断）。
//
// 2026-12-06 审查算了一笔账：原来是三个函数，注释还写着"clipRunes 11 处、splitSentences 8 处
// 调用者"，但那些调用点数的是 internal/reflect、internal/store、internal/extract、
// internal/digest、cmd/mnemo 里**各自本地定义的同名未导出副本** —— 未导出函数不可能跨包调用，
// 所以 clipRunes / splitSentences 在本包是零调用者的死代码，已删。
// 真要收敛去重，另起改动把各包副本并到一个导出工具包，而不是在本包留一份没人用的。

// runeLen 字符数（只用于判断"够不够长"）。
func runeLen(s string) int { return utf8.RuneCountInString(s) }
