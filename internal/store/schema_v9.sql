-- schema_v9.sql —— v8 → v9 迁移（2026-11-27）
--
-- 会话标题伪文档：**复述类召回的第三条路**（前两条是事件 FTS 与合成问）。
--
-- 为什么单独存一张表而不是复用 `cards_fts`（实测，见 Plan/22-记忆系统开源/mnemo-伪文档FTS-可行性结论.md）：
--   · `cards.text` 是卡片全文（digest + keywords），噪声远大于标题；把卡路常开
--     （`MNEMO_PRIOR_CARD=0.4`）复述只 +1，而精确集 −96；
--   · 只用**标题**的孤立通道，复述 hit@1 15 → 23；加查询类闸门后与现有排序融合 15 → 26，
--     其余五套集一条不掉。
--   · 塞更多内容（笔记/报错/命令/首末消息）反而降（21）—— 文档越长 idf 越钝。
--
-- 所以这张表**只放标题**（+ 它的 bigram 列），谁想加内容请先重做那份实验。
-- 派生表：`mnemo title build` 可整体重建；DROP 掉不影响会话记忆。

CREATE TABLE IF NOT EXISTS session_titles (
  session_id   TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  title        TEXT NOT NULL DEFAULT '',
  -- title_bigram 与 events/cards 同一套 CJK 2-gram（store.Bigrams），中文查询才能命中
  title_bigram TEXT NOT NULL DEFAULT '',
  built_at     INTEGER NOT NULL DEFAULT 0
);

CREATE VIRTUAL TABLE IF NOT EXISTS session_titles_fts USING fts5(
  title, title_bigram, content='session_titles', content_rowid='rowid',
  tokenize="unicode61 remove_diacritics 0"
);

-- 与 cards_fts 同一套触发器形状（external content 表必须手动同步三态）
DROP TRIGGER IF EXISTS session_titles_ai;
DROP TRIGGER IF EXISTS session_titles_ad;
DROP TRIGGER IF EXISTS session_titles_au;
CREATE TRIGGER session_titles_ai AFTER INSERT ON session_titles BEGIN
  INSERT INTO session_titles_fts(rowid, title, title_bigram)
  VALUES (new.rowid, new.title, new.title_bigram);
END;
CREATE TRIGGER session_titles_ad AFTER DELETE ON session_titles BEGIN
  INSERT INTO session_titles_fts(session_titles_fts, rowid, title, title_bigram)
  VALUES ('delete', old.rowid, old.title, old.title_bigram);
END;
CREATE TRIGGER session_titles_au AFTER UPDATE ON session_titles BEGIN
  INSERT INTO session_titles_fts(session_titles_fts, rowid, title, title_bigram)
  VALUES ('delete', old.rowid, old.title, old.title_bigram);
  INSERT INTO session_titles_fts(rowid, title, title_bigram)
  VALUES (new.rowid, new.title, new.title_bigram);
END;

UPDATE meta SET value = '9' WHERE key = 'schema_version';

PRAGMA user_version = 9;
