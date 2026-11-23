-- schema_v11.sql —— v10 → v11 迁移（2026-11-28）
--
-- 事实层（B1）：把"这个项目现在是什么样"沉淀成一条条有出处、会被取代的事实。
--
-- 为什么与 notes 分开：
--   · notes 是"我定了什么"（人写 / 零模型从标记句抽），项目归属靠 project 字段；
--   · facts 是"当时是什么状态"（模型从卡片结论段抽 `{subject, claim}`），
--     **同一 subject 新事实会取代旧事实**（superseded），这正是 notes 没有的时序语义。
--   两者互补，谁都不替代谁。
--
-- 为什么不建 FTS：facts 只有几百条（一个项目几十条），reflect 里用 bigram 重合排序就够；
-- 建索引的代价是每次写入维护两张虚表，换不来任何延迟收益。
--
-- 硬删级联：`forget session --hard` 会按 session_id 删掉它产的 facts（在 Go 侧做，
-- 因为 facts 也要走 tx —— 与 pages/page_sessions 同一套处理）。

CREATE TABLE IF NOT EXISTS facts (
  id            INTEGER PRIMARY KEY,
  project       TEXT NOT NULL DEFAULT '',
  subject       TEXT NOT NULL,                  -- 归一化主题键（小写、压空白）；归并按它
  subject_raw   TEXT NOT NULL DEFAULT '',       -- 人看的主题原文
  claim         TEXT NOT NULL,                  -- 一句话事实（必须能在素材里找到依据）
  state         TEXT NOT NULL DEFAULT 'active', -- active | superseded
  session_id    TEXT,                           -- 来源会话（硬删时级联）
  event_ids     TEXT NOT NULL DEFAULT '',       -- 出处事件 id（逗号分隔，回查用）
  superseded_by INTEGER,                        -- 被哪条取代
  built_at      INTEGER NOT NULL DEFAULT 0,
  model         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS ix_facts_key ON facts(project, subject, state);
CREATE INDEX IF NOT EXISTS ix_facts_session ON facts(session_id);

UPDATE meta SET value = '11' WHERE key = 'schema_version';

PRAGMA user_version = 11;
