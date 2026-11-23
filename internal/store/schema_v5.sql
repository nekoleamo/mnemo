-- schema_v5.sql —— v4 → v5 迁移（2026-11-26）
--
-- 只改一件事：**`events.text_norm` 从实体列改成虚拟生成列 `lower(text)`**。
--
-- 为什么（docs/bench-tuning.md §69，本机实测）：
--   · 这一列只是 text 的小写化副本（实测占 138 MB），而它的四个读者没有一个需要它落盘：
--     events_fts / events_trgm 的 external-content 列、子串路的 `instr(text_norm, ?)`、
--     `needlegen` 的 `text_norm LIKE` —— 生成列对它们都是透明的；
--   · 虚拟生成列**零存储**，读的时候现算 `lower(text)`。收益 ≈ 去掉一整列。
--
-- 两个坑，都在这里踩过：
--   1. **触发器监听列必须从 text_norm 改成 text**：实测 `AFTER UPDATE OF <生成列>` 在只改
--      text 时不触发（SQLite 只看 SET 列表里的列），不改的话打码之后 FTS/trgm 永久留旧词。
--   2. 两张 external-content 索引必须**重建**：它们之前按 Go 归一化（unicode.ToLower +
--      空白折叠 + 去零宽字符）建的，新列只做 ASCII 小写；不重建就是"索引与内容列不一致"。
--      空白折叠对 FTS 无意义（分词器本来就按空白切），真正有差别的只有非 ASCII 大写。
--
-- 迁移实测约 25 s（18.4 万事件：重写 events 表 + 重建两张 FTS）；跑之前请备份库文件。
-- 之后想立刻拿回空间跑 `mnemo db compact --vacuum`（本机 702 → 610 MB）。

DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;

ALTER TABLE events DROP COLUMN text_norm;
ALTER TABLE events ADD COLUMN text_norm TEXT GENERATED ALWAYS AS (lower(text)) VIRTUAL;

-- text_norm 变了来源 → 两张索引都得重建（trgm 还要重新套「≤500 字符 ∪ tool_result」）
INSERT INTO events_fts(events_fts) VALUES('rebuild');
INSERT INTO events_trgm(events_trgm) VALUES('delete-all');
INSERT INTO events_trgm(rowid, text_norm)
  SELECT id, text_norm FROM events WHERE length(text_norm) <= 500 OR kind = 'tool_result';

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
-- 监听 text（不是 text_norm）：见文件头的坑 1
CREATE TRIGGER events_au AFTER UPDATE OF text ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind = 'tool_result';
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind = 'tool_result';
END;

-- 迁移脚本必须自己推进版本（ensureSchema 不读库里的值）
PRAGMA user_version = 5;
UPDATE meta SET value = '5' WHERE key = 'schema_version';
