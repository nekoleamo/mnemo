-- schema_v7.sql —— v6 → v7 迁移（2026-11-27）
--
-- 加一张派生表：**会话 ↔ 提交**（`session_commits`）。
--
-- 为什么需要：`origin`/`review` 要能回答"这个 commit 是哪个会话、
-- 哪条提问产生的"。旧文档说"`sessions.git_rev` 列从 v1 就在，只是没人写" —— **那是过时口径**：
-- 2026-11-25 的 schema squash 已经把那五列（含 git_rev）删掉了，所以这里是**新表**而不是补写。
-- 也不再为它加回一列：一个会话产出多个提交，而 review 要的是 sha → 会话 的反查。
--
-- 数据来源全是**已有的事件文本**（零模型、零额外抓取）：`git commit` 的成功输出形如
--     [main 8583195] fix(overlay): Mac 代理端口回 10808
-- 扫描 tool_result / assistant 事件，抽出 sha 与标题，并记下它出现在哪一轮（origin 用它回溯提问）。
--
-- 派生表：可以随时 `DELETE FROM session_commits` 后由 maintain 重扫，不影响原始事实。

CREATE TABLE IF NOT EXISTS session_commits (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  sha        TEXT NOT NULL,          -- 短 sha（7~40 位，按输出原样存）
  subject    TEXT NOT NULL DEFAULT '',
  ts         INTEGER NOT NULL,       -- 该行事件的时间戳
  turn_idx   INTEGER NOT NULL,       -- 出现在哪一轮（回溯"哪条提问产生了它"）
  PRIMARY KEY (session_id, sha)
);
-- commit → 会话（origin/review 的主查询方向）
CREATE INDEX IF NOT EXISTS ix_commits_sha ON session_commits(sha);

UPDATE meta SET value = '7' WHERE key = 'schema_version';

PRAGMA user_version = 7;
