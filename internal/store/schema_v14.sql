-- v14（2026-11-29）：文档层两列 + 实体/关系三表 + project 回滚三列。
--
-- 一次装下 A/B 两条线的结构（方案：Plan/22-记忆系统开源/mnemo-文档语义检索与实体关系-方案.md §4.1）：
--   A1  doc_chunks.heading / text_rel + doc_chunks_fts 重建（字段权重 heading > text > rel）
--   B1  entities / entity_mentions（实体与提及；抽取器与分析在 B1 落地）
--   B2  relations（表先建、数据后填，过判定门才用）
--   B0  facts/notes/cards.project_raw（归一化前的原值，`normalize-projects --revert` 靠它读回）
--
-- **只加结构，不改数据**：project 的回填是独立作业（`mnemo db normalize-projects`），
-- 不塞进迁移 —— 迁移是不可逆的门，回填是可重试的作业，混在一起会把"升级失败"和"数据奇怪"
-- 变成同一种病。
--
-- 加列在 Go 里做（SQLite 没有 ADD COLUMN IF NOT EXISTS，见 ensureV14Columns）：
-- 存在"表已有列、user_version 还是旧的"状态（测试 fixture / 手改过的库 / 从备份恢复）。
-- **顺序不能反**：下面 FTS 的列名依赖那三/五列已存在。

PRAGMA user_version = 14;
UPDATE meta SET value = '14' WHERE key = 'schema_version';

-- ---- A1：doc_chunks_fts 重建（加 heading / text_rel 两列） ----
-- 为什么必须重建：external content 的 FTS 列集合写死在虚拟表里，加列只能 DROP + CREATE；
-- 而 DROP 会把索引内容一起扔掉 —— 所以后面必须跟一句 rebuild，否则升级后 `doc find`
-- 一个字都搜不到（表在、索引空，正是 v13 那次 `session_vectors` 静默失效的同一个病）。
-- 存量行的 heading/text_rel 是空的（迁移不改数据），下次 `mnemo doc index` 才会填上；
-- 空列不影响 text 的检索，只是"面包屑/路径"两项收益要等重建索引后才生效。
DROP TRIGGER IF EXISTS doc_chunks_ai;
DROP TRIGGER IF EXISTS doc_chunks_ad;
DROP TRIGGER IF EXISTS doc_chunks_au;
DROP TABLE IF EXISTS doc_chunks_fts;
CREATE VIRTUAL TABLE doc_chunks_fts USING fts5(
  heading, text, text_rel, text_bigram, content='doc_chunks', content_rowid='id',
  tokenize="unicode61 remove_diacritics 0"
);
CREATE TRIGGER doc_chunks_ai AFTER INSERT ON doc_chunks BEGIN
  INSERT INTO doc_chunks_fts(rowid, heading, text, text_rel, text_bigram)
    VALUES (new.id, new.heading, new.text, new.text_rel, new.text_bigram);
END;
CREATE TRIGGER doc_chunks_ad AFTER DELETE ON doc_chunks BEGIN
  INSERT INTO doc_chunks_fts(doc_chunks_fts, rowid, heading, text, text_rel, text_bigram)
    VALUES ('delete', old.id, old.heading, old.text, old.text_rel, old.text_bigram);
END;
-- external content 的 FTS5 必须有 UPDATE 触发器（漏了会让"改了文本查不到"，实测踩过）。
-- 监听列从 text/text_bigram 扩到 heading/text_rel：它们也是索引列。
CREATE TRIGGER doc_chunks_au AFTER UPDATE OF heading, text, text_rel, text_bigram ON doc_chunks BEGIN
  INSERT INTO doc_chunks_fts(doc_chunks_fts, rowid, heading, text, text_rel, text_bigram)
    VALUES ('delete', old.id, old.heading, old.text, old.text_rel, old.text_bigram);
  INSERT INTO doc_chunks_fts(rowid, heading, text, text_rel, text_bigram)
    VALUES (new.id, new.heading, new.text, new.text_rel, new.text_bigram);
END;
INSERT INTO doc_chunks_fts(doc_chunks_fts) VALUES('rebuild');

-- ---- B1：实体与提及 ----
-- 体积口径（v1 规则在真库上实测）：6706 个单位 → 3861 提及 / 1304 distinct，≈ 0.5 MB。
-- 先建表、后填数据：抽取器与 `mnemo ent` 在 B1 落，v14 只保证结构就位。
CREATE TABLE IF NOT EXISTS entities (
  id         INTEGER PRIMARY KEY,
  kind       TEXT NOT NULL,              -- env | cmd | pkg | path | port | model
  key        TEXT NOT NULL,              -- 字面量（给人看的形态）
  norm       TEXT NOT NULL,              -- 归一化（去 -/_、小写；B2 的模型只回字面 key，靠它对账）
  first_ts   INTEGER,
  last_ts    INTEGER,
  n_mentions INTEGER NOT NULL DEFAULT 0,
  UNIQUE(kind, norm)
);

-- 提及：同一条源被抽多次不产生重复行（PRIMARY KEY 就是幂等键）。
CREATE TABLE IF NOT EXISTS entity_mentions (
  entity_id  INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
  src_kind   TEXT NOT NULL,              -- note | fact | doc_chunk
  src_id     INTEGER NOT NULL,
  project    TEXT,
  session_id TEXT,
  ts         INTEGER,
  snippet    TEXT,                       -- 命中处前后 60 字
  PRIMARY KEY (src_kind, src_id, entity_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ix_mentions_ent ON entity_mentions(entity_id);

-- ---- B2：带类型的关系（空表；过判定门才有数据） ----
-- evidence 是 event id 且必填：没有证据的边一律拒收（"no relation without evidence"）。
CREATE TABLE IF NOT EXISTS relations (
  src        INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
  dst        INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL,              -- depends_on | replaced_by | runs_on | caused_by | involves | co_occurs
  evidence   INTEGER NOT NULL,
  session_id TEXT NOT NULL,
  project    TEXT NOT NULL,
  source     TEXT NOT NULL,              -- llm | rule
  ts         INTEGER NOT NULL,
  PRIMARY KEY (src, dst, kind, evidence)
) WITHOUT ROWID;

-- ---- B0：归一化回滚列 ----
-- 语义：NULL = 没回填过（原值没保存）；'' = 原值就是空串。用可空列而不是
-- `NOT NULL DEFAULT ''`，就是为了让 `--revert` 能区分"没动过"和"原来就是空"。
-- 三列都在 ensureV14Columns 里加（幂等）。
