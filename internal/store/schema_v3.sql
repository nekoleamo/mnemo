-- schema_v3.sql —— v2 → v3 迁移（2026-11-25）
--
-- 只改一件事：`events_trgm` 加 `detail=column`（**不存位置列表**）。
--
-- 为什么（docs/bench-tuning.md §66.2，本机实测）：
--   · 全量 323 MB → detail=column 227 MB；再加上 v2 的「≤500 字符 ∪ tool_result」规则，
--     子串索引从 323 MB 压到 **155 MB**；
--   · 代价：detail!=full 时 FTS5 **不支持短语查询**（直接报错），所以查询侧改成
--     "三元组 AND + `instr()` 逐字校验"（internal/retrieve 的 trgmCandidateSQL/trgmAndQuery）；
--   · 同一批 10 条 needle 上命中数完全一致，总耗时 90.6 ms → 43.1 ms（还快了）。
--
-- ⚠️ 这条迁移与代码是**绑在一起**的：schema 升到 3 之后，旧版二进制的短语查询会直接报
-- "phrase queries are not supported"，所以发版顺序必须是「先升二进制、再打开库」。
--
-- 索引重建实测约 10 s（15.5 万行）；跑之前请备份库文件。

DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;
DROP TABLE IF EXISTS events_trgm;

CREATE VIRTUAL TABLE events_trgm USING fts5(
  text_norm,
  content='events', content_rowid='id',
  tokenize="trigram", detail=column
);
-- 规则与 v2 一致：只索引「≤500 字符 ∪ kind='tool_result'」
INSERT INTO events_trgm(rowid, text_norm)
  SELECT id, text_norm FROM events WHERE length(text_norm) <= 500 OR kind = 'tool_result';

CREATE TRIGGER events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind = 'tool_result';
  INSERT INTO events_cjk(rowid, text_bigram) VALUES (new.id, new.text_bigram);
END;
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind = 'tool_result';
  INSERT INTO events_cjk(events_cjk, rowid, text_bigram) VALUES ('delete', old.id, old.text_bigram);
END;
CREATE TRIGGER events_au AFTER UPDATE OF text_norm, text_bigram ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind = 'tool_result';
  INSERT INTO events_cjk(events_cjk, rowid, text_bigram) VALUES ('delete', old.id, old.text_bigram);
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind = 'tool_result';
  INSERT INTO events_cjk(rowid, text_bigram) VALUES (new.id, new.text_bigram);
END;

-- 迁移脚本必须自己推进版本（ensureSchema 不读库里的值）
PRAGMA user_version = 3;
UPDATE meta SET value = '3' WHERE key = 'schema_version';
