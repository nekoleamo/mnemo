-- schema_v4.sql —— v3 → v4 迁移（2026-11-26）
--
-- 只改一件事：**`events.text_bigram` 这一列删掉，bigram 只活在中索引里**。
--
-- 为什么（docs/bench-tuning.md §67，本机实测）：
--   · 同一份 bigram 现在存了两遍 —— `events.text_bigram` 一列（约 92 MB）+ `events_cjk` 的索引；
--   · 全仓**没有任何地方读回那一列**：召回只 `MATCH` + 取 rowid，redact 是它唯一的读者（写侧不算）；
--   · 改成 contentless（`content=''` + `contentless_delete=1`）后，索引只留一份，读音量少一列。
--
-- ⚠️ contentless 的代价，写在这里免得后人再撞：
--   1. legacy 的 `INSERT INTO events_cjk(events_cjk, rowid, …) VALUES('delete', …)` **不再可用**
--      （实测报错），所以三个触发器里 cjk 那三行必须去掉，改由 Go 侧显式维护删除/写入
--      （internal/store/ingest.go 的 InsertEvents、redact.go 的 RedactScan、forget.go 的硬删）；
--   2. 删行必须真的 `DELETE FROM events_cjk WHERE rowid=?` —— 漏了就是幽灵行，
--      只有 `integrity-check` 能查出来（internal/store/cjk_index_test.go 守这条）。
--
-- 迁移顺序是**先灌新表、再删列**（删列会重写 events 表，之后再灌就要重新算 bigram，
-- 而 Go 侧算 bigram 的规则一旦变化，存量索引就会新旧混装）。
-- 实测约 8 s（18 万事件），跑之前请备份库文件；迁移后库里会留 free page，
-- 想立刻拿回空间跑 `mnemo db compact --vacuum`（本机 835 → 783 MB）。

DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;

-- 0) 两张**坏视图**：底表 llm_calls / jobs 在 squash 时就删了，但视图留在库里。
-- 平时没人查它们所以不报错，而 `ALTER TABLE events DROP COLUMN` 会让 SQLite 重解析整个 schema，
-- 当场报 "no such table: llm_calls" → 迁移失败（实测）。先删（零引用，全仓无任何查询用它）。
DROP VIEW IF EXISTS v_cost_by_day;
DROP VIEW IF EXISTS v_jobs_pending;

-- 1) 换了形态的 cjk 索引：从 events.text_bigram 一次性灌满
DROP TABLE IF EXISTS events_cjk;
CREATE VIRTUAL TABLE events_cjk USING fts5(
  text_bigram,
  content='', contentless_delete=1,
  tokenize="unicode61 remove_diacritics 0"
);
INSERT INTO events_cjk(rowid, text_bigram)
  SELECT id, text_bigram FROM events WHERE text_bigram IS NOT NULL AND text_bigram <> '';

-- 2) 删列（381 行的表，SQLite 3.35+ 原生支持；此时已没有视图/索引/触发器引用它）
ALTER TABLE events DROP COLUMN text_bigram;

-- 3) 重建触发器（不再碰 events_cjk）
CREATE TRIGGER events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind = 'tool_result';
END;
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind = 'tool_result';
END;
CREATE TRIGGER events_au AFTER UPDATE OF text_norm ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind = 'tool_result';
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind = 'tool_result';
END;

-- 迁移脚本必须自己推进版本（ensureSchema 不读库里的值）
PRAGMA user_version = 4;
UPDATE meta SET value = '4' WHERE key = 'schema_version';
