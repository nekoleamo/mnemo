package main

import (
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// 随二进制发布的「mnemo 技能」：告诉模型**什么时候该查历史、怎么问**。
//
// 为什么需要它（不是可有可无的装饰）：MCP 的工具描述只有 ~122 token，能说清"有这个工具"，
// 说不清"什么时候该用"。（早先那套记忆系统有两个技能做这件事，退役时一起删了）——
// 结果就是模型知道有记忆层，却很少想起来查。技能的成本只有几百 token，
// 而且是**按需加载**（不进常驻提示）。
//
// 两个落点：pi 的技能树（分类目录下）与 Claude Code 的 ~/.claude/skills。
// 都没有就不创建目录（与钩子同一套规矩）。

//go:embed mnemo-skill.md
var skillTemplate string

// skillVersion 技能文件里的版本标记（doctor 用它判断"装的是不是随二进制发布的版本"）。
const (
	skillVersionNum = 3
	skillVersion    = "mnemo-skill-version: 3"
)

// skillMarkerVersion 文件里的版本标记号（0 = 没有标记 = 用户自己写过，别覆盖）。
//
// 为什么要区分"旧版生成文件"和"用户编辑过"：两者内容都与当前模板不同，但处理方式相反 ——
// 旧版（带旧的 mnemo-skill-version 标记）应当**升级**，手改的（没有标记）必须**保留**。
// 2026-11-29 之前只判断"含不含当前版本"，于是本机那份 v2 生成文件被当成"用户编辑"永远保留，
// doctor 一直 warn（而它其实只是旧了）。
func skillMarkerVersion(content string) int {
	i := strings.LastIndex(content, "mnemo-skill-version:")
	if i < 0 {
		return 0
	}
	rest := strings.TrimSpace(content[i+len("mnemo-skill-version:"):])
	end := strings.IndexAny(rest, " -\n\r*/")
	if end > 0 {
		rest = rest[:end]
	}
	n, err := strconv.Atoi(strings.Trim(rest, ">/ "))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// skillCopy 技能正文（尾部带上版本标记，便于判断是否需要更新）。
func skillCopy() string {
	body := strings.TrimRight(skillTemplate, "\n")
	return body + "\n\n<!-- " + skillVersion + " -->\n"
}

// skillTargets 要写的技能文件（父目录存在才写）。
func skillTargets(home string) []string {
	var out []string
	if dirExists(filepath.Join(home, ".pi", "agent", "skills")) {
		out = append(out, filepath.Join(home, ".pi", "agent", "skills", "05-infra", "mnemo", "SKILL.md"))
	}
	if dirExists(filepath.Join(home, ".claude")) {
		out = append(out, filepath.Join(home, ".claude", "skills", "mnemo", "SKILL.md"))
	}
	return out
}

// installSkill 把技能写到各 harness 的技能树里（幂等：同版本不重写）。
func installSkill(out io.Writer, home string, dry, force bool) error {
	targets := skillTargets(home)
	if len(targets) == 0 {
		fmt.Fprintln(out, "技能：未检测到 pi / Claude Code（跳过）")
		return nil
	}
	for _, target := range targets {
		cur, err := os.ReadFile(target)
		switch {
		case err == nil && !force:
			curV := skillMarkerVersion(string(cur))
			switch {
			case curV == skillVersionNum:
				fmt.Fprintf(out, "技能：%s 已是最新（%s）\n", target, skillVersion)
				continue
			case curV > skillVersionNum:
				// 比当前二进制还新（换过更新的版本又退了二进制）：不动
				fmt.Fprintf(out, "技能：%s 是 v%d（比随包的 v%d 新）→ 不动\n", target, curV, skillVersionNum)
				continue
			case curV > 0:
				// 旧版生成文件 → 升级是纯增益（不会被当成"用户编辑"永远留着）
				if dry {
					fmt.Fprintf(out, "（dry）会把技能 %s 从 v%d 升级到 v%d\n", target, curV, skillVersionNum)
					continue
				}
				if err := os.WriteFile(target, []byte(skillCopy()), 0o644); err != nil {
					return err
				}
				fmt.Fprintf(out, "技能：%s 已从 v%d 升级到 v%d\n", target, curV, skillVersionNum)
				continue
			default:
				// 没有版本标记 = 人自己写的：不覆盖（那是他的东西），只提示
				fmt.Fprintf(out, "⚠ 技能 %s 已被手工编辑（无版本标记）→ 保留；要换成随包的版本：mnemo setup --force-hook\n", target)
				continue
			}
		case err != nil && !os.IsNotExist(err):
			return err
		}
		if dry {
			fmt.Fprintf(out, "（dry）会写入技能 %s（%s）\n", target, skillVersion)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(skillCopy()), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "技能：已写入 %s（模型知道何时该查历史）\n", target)
	}
	return nil
}

// checkSkill doctor 用：harness 在、但技能没装（或版本旧）时提一句。
func checkSkill(out io.Writer, warn func(string, ...any), ok func(string, ...any), home string) {
	targets := skillTargets(home)
	if len(targets) == 0 {
		return
	}
	installed, stale, edited := 0, 0, 0
	for _, target := range targets {
		b, err := os.ReadFile(target)
		if err != nil {
			continue
		}
		switch v := skillMarkerVersion(string(b)); {
		case v == skillVersionNum:
			installed++
		case v > 0:
			stale++ // 带旧标记 = 生成文件的旧版，`mnemo setup` 会升级
		default:
			edited++ // 没有标记 = 人写的，保留是对的（不是问题）
		}
	}
	switch {
	case installed == len(targets):
		ok("mnemo 技能已安装（%d 处，%s）", installed, skillVersion)
	case installed+edited == len(targets) && stale == 0:
		fmt.Fprintf(out, "· mnemo 技能 %d/%d 处随包版本（其余是手工编辑的，保留）\n", installed, len(targets))
	case stale > 0:
		warn("mnemo 技能是旧版（v%d → v%d，安全升级）→ mnemo setup", skillVersionNum-1, skillVersionNum)
	default:
		fmt.Fprintf(out, "· mnemo 技能未安装（模型不知道何时该查历史）→ mnemo setup\n")
	}
}
