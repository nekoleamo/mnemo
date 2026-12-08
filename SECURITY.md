# 安全

## 这个程序会碰什么

mnemo 把**你自己的** agent 会话记录索引成一个本地 SQLite 文件（默认 `~/.mnemo/mnemo.db`）：

- 默认只读本机目录（`~/.pi/agent/sessions`、`~/.claude/projects`、`$CODEX_HOME/sessions`），
  不发网络请求（base 档零模型；pro 档只把**查询串**发给你自己配的 embedding 端点）。
- 入库时就地对明文凭据打码（`internal/redact`）：`sk-…`/`ghp_…`/私钥块/`xoxb-…` 在写库那一处
  换成 `sk-1…f9a2` 形态，避免顺着注入、`sync`、备份三条路扩散。**打码是尽力而为，不是保证** ——
  别把含生产凭据的会话喂给它还指望它挡住。
- `mnemo ui` 只监听回环地址、校验 `Host`、带 CSP；写操作走"确认页 → POST + CSRF"，不执行任意命令
  （`llm_cmd` 这类用户配置的批处理命令只在 `maintain` 里由 CLI 调用，不从浏览器触发）。

## 报告漏洞

**主渠道：开一个不含细节的 issue**（就说"有个安全问题想私下报告"，不要写复现步骤），
我会回你一条能私下继续的通道，细节在那里说。

如果 Security 标签页里有 **Report a vulnerability** 按钮（GitHub Private vulnerability reporting
已开启），那它更优：直接走它，连"先开公开 issue"这一步都省了。

**别在公开 issue 里贴**：可复现的注入构造、能读到别人会话的路径、以及任何真实凭据
（哪怕是打码后的）。

我这边承诺：48 小时内回第一句；确认后先给修复或缓解建议，再谈公开时间线。

## 不在范围内

- 你自己机器上的其他进程能读 `~/.mnemo/mnemo.db`（文件权限问题，不是本程序的边界）
- 你配置的 embedding / 批处理端点的安全性
- 把 `mnemo ui` 反向代理到公网之后的任何问题（它只该在本机用）
