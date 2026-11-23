-- schema_v6.sql —— v5 → v6 迁移（2026-11-26）：`text_norm` 改回**实体列**
--
-- 为什么回滚（docs/bench-tuning.md §71）：
--   v5 把 `text_norm` 做成虚拟生成列 `lower(text)`，省了 119 MB。但 SQLite 的 `lower()`
--   **只折 ASCII**，而 Go 侧 `store.Normalize` 用的是 `unicode.ToLower` + 空白折叠 + 去零宽字符。
--   全库 184 844 条事件里有 **307 条（0.17%）** 含"非 ASCII 大写"（西里尔/希腊/带重音字母），
--   它们的 FTS/子串索引 token 与查询侧不再完全等价 —— 按"只在保证质量的前提下压缩"的口径，
--   宁可多花 119 MB 也不留这个折返。
--
-- ⚠️ 脚本只做 DDL，**数据回填与索引重建在 Go 里做**（`store.finishV6`）：
--   `text_norm` 必须用 Go 的 Normalize 生成，SQL 表达不出来；顺序是
--   回填 → 重建 events_fts / events_trgm → 补建触发器（此时触发器还没建，避免逐行触发索引写）。
--
-- 迁移实测约 40 s（18.4 万事件：重写表 + 重建两张索引），跑之前请备份库文件。

DROP TRIGGER IF EXISTS events_ai;
DROP TRIGGER IF EXISTS events_ad;
DROP TRIGGER IF EXISTS events_au;

-- 删掉 v5 的生成列，换成可空的实体列（回填完再由 Go 校验，不再加 NOT NULL —— SQLite 不支持后加）
ALTER TABLE events DROP COLUMN text_norm;
ALTER TABLE events ADD COLUMN text_norm TEXT;

-- 旧索引是按 lower(text) 建的，回填之后要整体重建；先把它们清空，免得任何一条路径读到混合口径
INSERT INTO events_fts(events_fts) VALUES('delete-all');
INSERT INTO events_trgm(events_trgm) VALUES('delete-all');

-- 迁移脚本必须自己推进版本（ensureSchema 不读库里的值）
PRAGMA user_version = 6;
UPDATE meta SET value = '6' WHERE key = 'schema_version';
-- 清掉 v5 的完成标记，让 Go 侧知道"这次要回填"
DELETE FROM meta WHERE key = 'text_norm_version';
