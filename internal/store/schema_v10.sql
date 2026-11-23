-- schema_v10.sql —— v9 → v10 迁移（2026-11-28）
--
-- 深挖重排的离线缓存：`--deep` 实测 16 s/查询（bench-tuning §43），而**同一批查询会被反复问**。
-- 把"查询 + 候选集"的重排结果存下来，命中就省掉一次模型往返。
--
-- 为什么键是 (qhash, cand_hash) 而不是只 qhash：
--   cand_hash 是"重排前 20 条候选（顺序 + 会话 id）"的 hash。库一增量索引，候选集就会变，
--   旧的排名对新候选集不成立 —— 让它自动失效比加一个"什么时候清缓存"的策略可靠得多。
--
-- 为什么这张表可以随时 DROP：它只是缓存。丢了最多是下一次 deep 慢 16 s。
-- 不参与召回排名、不参与注入、不写 query_log（写日志会自我污染评测口径，§80）。

CREATE TABLE IF NOT EXISTS deep_cache (
  qhash     TEXT NOT NULL,             -- 归一化查询的 sha256 前 8 字节（hex）
  cand_hash TEXT NOT NULL,             -- 候选集（顺序 + id）的 sha256 前 8 字节（hex）
  q_norm    TEXT NOT NULL DEFAULT '',  -- 归一化查询原文（排障时人看；不参与键）
  ranked    TEXT NOT NULL,             -- 重排后的 session_id 顺序（JSON 数组）
  model     TEXT NOT NULL DEFAULT '',  -- 产出它的批处理命令（换模型后能看出是旧结果）
  built_at  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (qhash, cand_hash)
);
CREATE INDEX IF NOT EXISTS ix_deep_cache_built ON deep_cache(built_at);

UPDATE meta SET value = '10' WHERE key = 'schema_version';

PRAGMA user_version = 10;
