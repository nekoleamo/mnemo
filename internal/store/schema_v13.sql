-- v13（2026-11-29）：sessions.facts_at —— 事实层"跑过这一轮"的标记。
--
-- 为什么需要它（真库实跑踩到）：事实层的队列口径是"还没有事实的会话"，而**抽出 0 条也是
-- 合法结局**（很多会话只有工具输出、没有结论）。于是那些会话永远待在"待处理"里，
-- `--limit 1` 的批处理每轮都挑同一个空会话重跑 —— 384 个会话的免费档回填跑到 293 轮时
-- 有 276 轮全是同一个会话的"新增 0 条"，队列一动不动（pending 384 → 367 就停住了）。
--
-- 解法：把"这轮处理完了"和"抽到了事实"分开记。facts_at > 0 = 已经跑过（含 0 条产出的那种），
-- 队列按 facts_at = 0 挑会话；`fact build --redo` 无视它（换提示词/换模型后重跑）。
--
-- 加列本身在 Go 里做（SQLite 没有 ADD COLUMN IF NOT EXISTS，见 ensureV13Columns）：
-- 存在"表已有列、user_version 还是旧的"状态（测试 fixture / 手改过的库 / 从备份恢复）。

PRAGMA user_version = 13;
UPDATE meta SET value = '13' WHERE key = 'schema_version';

-- 回填"已经产出过事实的会话"也在 Go 里做（见 ensureV13Columns）：
-- 纯 SQL 的回放顺序里 facts_at 这一列还不存在（加列必须走 Go 的幂等逻辑）。
