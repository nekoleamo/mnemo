-- schema_v12.sql —— v11 → v12 迁移（2026-11-28）
--
-- 这次一次性装三样"从外部系统借来的东西"，都是纯增量的数据层，不改任何现有语义：
--
--  1) 事实层的**双时间轴**（valid_at / invalid_at）：
--     以前 superseded 只表达"现在不是它了"，表达不了"它曾经在哪个时间段为真"。
--     于是「三月份的时候这个决定是什么」这类问题只能靠 built_at 猜，而一次重建会把
--     built_at 全刷成"此刻"。现在写入时记 valid_at（事实成立时间），被取代时记 invalid_at。
--     刻意**不引入**摄取时间（ingested_at）：会话本身有 started_at，重建可追溯，
--     多一列只是多一个会写错的地方。
--
--  2) 笔记之间的**边**（链接化）：notes 一直是"一堆孤立的结论"。
--     边先只做零模型的（bigram 重合 + 同项目同 kind 加权），建在维护期批量算，
--     不做"每写一条都调模型重链接"。默认不参与召回（通道先存在，能不能涨分要量）。
--
--  3) 笔记的 **importance**（零模型规则打分）：以前注入只看命中强度，
--     没有"这条有多重要"的维度。这里只存一个 0~1 的数（零模型规则算：kind 权重 + 被命中次数），
--     排序里当**平手时的次序**用，不改变主分数。
--
-- 三样都默认保守：边不参与召回、importance 只做 tie-break、valid_at 缺省回落到 built_at。

-- 1) 事实层双时间轴
-- ⚠️ 加列在 Go 里做（ensureFactsWindow / ensureNotesImportance）：SQLite 没有
-- `ADD COLUMN IF NOT EXISTS`，而测试 fixture 与"表已有列、版本号还是旧的"这种状态都真实存在，
-- 纯 SQL 会直接报 duplicate column（与 v8 的 cards.lead 同一个坑）。
UPDATE facts SET valid_at = built_at WHERE valid_at = 0;
UPDATE facts SET invalid_at = built_at WHERE state = 'superseded' AND invalid_at = 0;
CREATE INDEX IF NOT EXISTS ix_facts_window ON facts(project, subject, valid_at, invalid_at);

-- 2) 笔记之间的边（谁跟谁相关）
CREATE TABLE IF NOT EXISTS note_links (
  src       INTEGER NOT NULL,              -- 源笔记 id
  dst       INTEGER NOT NULL,              -- 目标笔记 id
  kind      TEXT NOT NULL DEFAULT 'related', -- related | duplicates | contradicts
  weight    REAL NOT NULL DEFAULT 0,       -- 0~1（零模型相似度；pro 可以覆盖成模型判定的置信）
  built_at  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (src, dst, kind)
);
CREATE INDEX IF NOT EXISTS ix_note_links_dst ON note_links(dst, weight DESC);

-- 3) importance（加列同样在 Go 里）
UPDATE notes SET importance = 0.5 WHERE importance = 0;

UPDATE meta SET value = '12' WHERE key = 'schema_version';

PRAGMA user_version = 12;
