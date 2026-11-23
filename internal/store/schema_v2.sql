-- schema_v2.sql —— v1 → v2 迁移（2026-11-25）
--
-- 只改一件事：`events_trgm`（子串兜底索引）只索引「≤500 字符 ∪ kind='tool_result'」的事件。
--
-- 为什么（docs/bench-tuning.md §66，1.0 GB 真机实测）：
--   · trigram 索引是原文的 3~3.5 倍（323 MB），但它几乎全来自长事件；
--   · 关掉整条子串路 -23 needles @1，而"只索引短事件 + 全部 tool_result"实测
--     669/674/674 **一条不掉**（报错类 needle 都在 tool_result 里，长 tool_call JSON 最占字节最没用）；
--   · 省 101 MB（1004 → 903 MB），查询侧完全不改（还是短语查询）。
--
-- 执行代价（本机实测）：重建 15.5 万行的 trgm ≈ 10 s。跑之前请备份库文件。
--
-- 注意两条：
--   1. **不能用 `INSERT INTO events_trgm(events_trgm) VALUES('rebuild')`** —— rebuild 会按
--      content='events' 把**全部**行重新灌进去，过滤条件就丢了。必须自己带 WHERE 重灌。
--   2. 删/改的触发器也要带同一条件，否则 FTS5 会去删一条从没索引过的行（文档计数错乱）。

DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;

-- 清空索引，再只灌符合规则的行（'delete-all' 对 external-content FTS5 有效）
INSERT INTO events_trgm(events_trgm) VALUES('delete-all');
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

-- 版本号：迁移脚本**必须**自己写 user_version，否则下次打开会重跑一遍（ensureSchema 只按
-- 本地循环变量推进，不读库里的值）。
PRAGMA user_version = 2;
UPDATE meta SET value = '2' WHERE key = 'schema_version';
