# 把别的 harness 接进 mnemo

目标：**记忆跨 harness 共享**，而不是"在每个 harness 里都攒一堆会话"。
三条接入路径，按"你能拿到什么"选：

| 路径 | 适合 | 能拿到 | 成本 |
|---|---|---|---|
| **转写文件适配**（`mnemo index --source pi\|claude`） | 有会话 JSONL 落盘的 harness（pi、Claude Code） | 完整回合、工具调用、退出码 | 零配置，但要等落盘 |
| **hook**（`claude-code.sh`） | 有 hook 协议的 harness（Claude Code） | 这一刻的 prompt、工具调用、结果 | 一个脚本 + 两行 settings |
| **wrapper / 通用入口**（`generic.sh`） | 没有 hook 也没有 JSONL 的（Cursor、Copilot Chat、自建脚本、shell 管道） | 你喂进去的那段文本 | 一行调用 |

三条可以并存：hook 补"当场"，adapter 补"全量"，最后都落在同一张 `events` 表、同一套 FTS、同一份召回里。

## 1. Claude Code（官方 hook 协议）

```jsonc
// ~/.claude/settings.json
{
  "hooks": {
    "UserPromptSubmit": [{ "hooks": [{ "type": "command",
      "command": "~/Documents/Working/mnemo/scripts/hooks/claude-code.sh" }] }],
    "PostToolUse": [{ "matcher": "Bash|Read|Edit|Write", "hooks": [{ "type": "command",
      "command": "~/Documents/Working/mnemo/scripts/hooks/claude-code.sh" }] }]
  }
}
```

hook 只补增量（prompt / 工具调用 / 工具结果），完整回合仍由 `mnemo index --source claude` 从
`~/.claude/projects/*.jsonl` 补 —— **不重复**：事件去重键是会话内 hash，同一段文本写两次只留一条。

## 2. 任何能跑 shell 的（generic.sh）

```bash
MNEMO_SESSION=my-session MNEMO_SOURCE=cursor ./scripts/hooks/generic.sh "用户说了什么"
echo "回答内容" | MNEMO_ROLE=assistant ./scripts/hooks/generic.sh
```

环境变量：`MNEMO_BIN` / `MNEMO_DB` / `MNEMO_SESSION` / `MNEMO_SOURCE` / `MNEMO_ROLE`。

## 3. 自己写（直接喂 NDJSON）

```bash
printf '%s\n' '{"session_id":"x","project":"/repo","role":"user","text":"…"}' | mnemo ingest --source mytool
```

字段与别名见 `mnemo ingest --help`。

## 自测

```bash
scripts/hooks/selftest.sh      # 用临时库跑两个 hook，断言事件写进去、能被召回
```
