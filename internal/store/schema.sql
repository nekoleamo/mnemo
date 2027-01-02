-- mnemo 数据模型草案 v1（SQLite，WAL）
-- 约定：
--   1) 只用 SQLite 内建能力（FTS5、JSON1、WAL），不依赖扩展；向量表为可选
--   2) base 档的 1..14 节全部启用；15.. 为 pro 派生层（切到 base 时保留但不再刷新）
--   3) 所有时间统一 UTC、ISO-8601 字符串（或 unix ms，二选一，此处用 ms INTEGER）
--   4) 迁移靠 PRAGMA user_version；只向上自动

PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
PRAGMA synchronous = NORMAL;

-- ============ 元信息 ============
CREATE TABLE meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
-- 约定键：schema_version / tier / install_id / created_at / embedding_signature

-- ============ 采集源 ============
CREATE TABLE sources (
  id            TEXT PRIMARY KEY,          -- 'pi' | 'claude' | 'codex' | 'cursor' ...
  kind          TEXT NOT NULL,             -- jsonl | sqlite | http
  root          TEXT NOT NULL,
  enabled       INTEGER NOT NULL DEFAULT 1,
  cursor_json   TEXT,                      -- 每源自有游标（文件→字节偏移 / sqlite→rowid）
  last_ok_at    INTEGER,                   -- 最近一次成功索引（驱动 doctor 告警）
  last_error    TEXT,
  last_error_at INTEGER,
  avg_interval_ms INTEGER                -- 平滑后的索引间隔，用于 2× 超时判定
);

-- ============ 会话 / 事件（base 主体） ============
CREATE TABLE sessions (
  id           TEXT PRIMARY KEY,           -- 源侧原生 id（pi 的 uuid）
  source_id    TEXT NOT NULL REFERENCES sources(id),
  harness      TEXT NOT NULL,
  project      TEXT NOT NULL,              -- git root 规范化后的路径
  cwd          TEXT,
  started_at   INTEGER NOT NULL,
  ended_at     INTEGER,
  turn_count   INTEGER NOT NULL DEFAULT 0,
  title        TEXT,                       -- 首轮 user 意图（截断 120 字）
  deleted_at   INTEGER,                    -- soft delete；重建索引不复现
  facts_at     INTEGER NOT NULL DEFAULT 0, -- v13：事实层"这轮跑过了"（抽出 0 条也算，防队列空转）
  -- v22：父会话（wf 子会话 / pi 的 subagent 会话都挂在这里）。空 = 顶层会话。
  -- 有了这条边，"上一轮规划阶段定了什么"才能跨会话取证据；没有它只能靠时间邻近猜。
  parent_id    TEXT NOT NULL DEFAULT ''
);
-- 2026-11-25 删掉 abstract / files_json / outcome / tokens_est / git_rev 五列：
-- 从来没有代码写过它们（真机库 484 会话全 NULL）；摘要已有 cards.digest，
-- 文件集合 = SELECT DISTINCT path FROM events。
CREATE INDEX ix_sessions_project_time ON sessions(project, started_at DESC);
CREATE INDEX ix_sessions_source ON sessions(source_id, started_at DESC);
CREATE INDEX ix_sessions_parent ON sessions(parent_id);

CREATE TABLE events (
  id         INTEGER PRIMARY KEY,
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  turn_idx   INTEGER NOT NULL,
  ts         INTEGER NOT NULL,
  role       TEXT NOT NULL,                -- user|assistant|tool|system
  kind       TEXT NOT NULL,                -- turn|tool_call|tool_result|edit|decision|checkpoint
  text       TEXT NOT NULL,                -- 已脱敏
  -- 归一化（小写/去重空白/去零宽/保留符号）供 FTS，**Go 侧 store.Normalize 生成**。
  -- schema v5 曾把它改成虚拟生成列 `lower(text)`（省 138 MB），v6 又改回实体列：
  -- SQLite 的 lower() 只折 ASCII，非 ASCII 大写不折（全库 0.17% 事件含这类字符），
  -- 与 Go 的 unicode.ToLower 不完全等价 —— 按"只在保证质量的前提下压缩"的口径回滚（§71）。
  text_norm  TEXT NOT NULL,
  tool_name  TEXT,
  path       TEXT,
  exit_code  INTEGER,
  hash       TEXT NOT NULL                 -- xxhash(text_norm)，去重
);
-- 去重键 = (会话, 内容哈希)：同一批文件重复索引仍然幂等，
-- 但**不同会话里的相同文本必须都留下**（全局唯一会丢掉跨会话重复的报错原文，实测丢 6.3% 事件）。
CREATE UNIQUE INDEX ux_events_hash ON events(session_id, hash);
CREATE INDEX ix_events_session ON events(session_id, turn_idx);
CREATE INDEX ix_events_path ON events(path) WHERE path IS NOT NULL;
CREATE INDEX ix_events_kind ON events(kind, ts DESC);


-- 会话 ↔ 提交（派生：从 `git commit` 输出里扫出来的短 sha 与标题）。
-- 为什么是关系表而不是只留 sessions.git_rev：一个会话产出多个提交，
-- 而 origin/review 要的是 sha → 会话 的反查。见 schema_v7.sql 的说明。
CREATE TABLE IF NOT EXISTS session_commits (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  sha        TEXT NOT NULL,
  subject    TEXT NOT NULL DEFAULT '',
  ts         INTEGER NOT NULL,
  turn_idx   INTEGER NOT NULL,
  PRIMARY KEY (session_id, sha)
);
CREATE INDEX IF NOT EXISTS ix_commits_sha ON session_commits(sha);

-- 大 tool 输出外置（只要 events.text 被截断就存全文，阈值 = 内联上限；zstd 压缩）
CREATE TABLE event_blobs (
  event_id INTEGER PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE,
  codec    TEXT NOT NULL,                  -- zstd | none
  data     BLOB NOT NULL
);

-- ============ 全文索引（三表：unicode61 英文/代码 + cjk-bigram 中文 + trigram 子串） ============
-- 实测约束（2026-11-22）：FTS5 trigram 要求查询 ≥3 字符，中文两字词（"记忆"/"构建"/"报错"）**必然查不到**；
-- 因此中文默认走 bigram 预切表（索引侧与查询侧都切，零外部词典依赖），trigram 只做 ≥3 字的子串兜底。
CREATE VIRTUAL TABLE events_fts USING fts5(
  text_norm,
  content='events', content_rowid='id',
  tokenize="unicode61 remove_diacritics 2"
);
-- 子串兜底表只索引"**短事件 + 全部 tool_result**"（2026-11-25，§66 实测）：
--   · trigram 索引是原文的 3~3.5 倍，而体积几乎全在长事件里；
--   · 关掉它 -23 @1，但"只索引 ≤500 字符 ∪ tool_result"实测 **0 损失**（669/674/674）——
--     报错类 needle 都在 tool_result 里，长 tool_call JSON 占字节最多却最没用。
-- 规则常量见前一行的注释，改它要重跑 needles + xling + 复述（见 docs/bench-tuning.md §66）。
-- detail=column：**不存位置列表**（省 96 MB），代价是不支持短语查询 —— 查询侧改用
-- "三元组 AND + `instr()` 逐字校验"（`internal/retrieve` 的 trgmCandidateSQL），
-- 实测同一批 needle 命中数完全一致、10 条查询 90.6→43.1 ms。
CREATE VIRTUAL TABLE events_trgm USING fts5(
  text_norm,
  content='events', content_rowid='id',
  tokenize="trigram", detail=column
);
-- 中文/混合：bigram 预切（"记忆系统" → "记 忆 系 统"，查询侧同样切后做短语匹配 "记 忆"）
-- content='' + contentless_delete=1：**bigram 只存在索引里，不再占 events 一列**（2026-11-26，§67）。
-- 原来 events.text_bigram 与这张表的索引各存一份 bigram（实测 92 MB），而全仓没有任何地方读回
-- 那一列（召回只 MATCH + rowid）。contentless 的代价是 legacy `'delete'` 命令不可用，所以 events
-- 的写 / 改 / 删都在 Go 侧显式维护这张表（ingest.go / redact.go / forget.go）。
CREATE VIRTUAL TABLE events_cjk USING fts5(
  text_bigram,
  content='', contentless_delete=1,
  tokenize="unicode61 remove_diacritics 0"
);
-- trgm 的写/删都要**按同一条件**过滤：写成无条件 delete 会让 FTS5 去删一条从没索引过的行
-- （文档计数错乱，integrity-check 会报）。条件里的长度按字符（SQLite length(TEXT)=字符数）。
CREATE TRIGGER events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind IN ('tool_result','summary');
END;
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind IN ('tool_result','summary');
END;
-- ⚠️ external-content 的 FTS5 必须有 UPDATE 触发器，否则改文本后索引与表不一致（实测：漏写 UPDATE 导致新词查不到）
-- ⚠️ 监听列必须是 **text** 而不是 text_norm：v5 起 text_norm 是虚拟生成列，实测
-- `AFTER UPDATE OF <生成列>` 在只改 text 时**不会触发**（触发器只认 SET 列表里的列）。
CREATE TRIGGER events_au AFTER UPDATE OF text, text_norm ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text_norm) VALUES ('delete', old.id, old.text_norm);
  INSERT INTO events_trgm(events_trgm, rowid, text_norm)
    SELECT 'delete', old.id, old.text_norm WHERE length(old.text_norm) <= 500 OR old.kind IN ('tool_result','summary');
  INSERT INTO events_fts(rowid, text_norm) VALUES (new.id, new.text_norm);
  INSERT INTO events_trgm(rowid, text_norm)
    SELECT new.id, new.text_norm WHERE length(new.text_norm) <= 500 OR new.kind IN ('tool_result','summary');
END;

-- ============ 显式记忆（人写 / 模型提议 / repo 共享） ============
CREATE TABLE notes (
  id             INTEGER PRIMARY KEY,
  project        TEXT NOT NULL DEFAULT '*',   -- '*' = 全局
  scope          TEXT NOT NULL DEFAULT 'local', -- local | repo | global
  kind           TEXT NOT NULL,               -- convention | decision | gotcha | rejected | todo | fact
  state          TEXT NOT NULL DEFAULT 'accepted', -- accepted|rejected|superseded|pending
  text           TEXT NOT NULL,
  text_bigram    TEXT,                       -- CJK bigram 预切（notes_cjk 的 external content 列，写路径填）
  tags_json      TEXT,
  pinned         INTEGER NOT NULL DEFAULT 0,  -- 1 = 人工编辑，模型只能提议 pending_revision
  source_session TEXT,
  source_event   INTEGER,
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL,
  superseded_by  INTEGER REFERENCES notes(id),
  prev_text      TEXT,                      -- 改写前正文（note review 显示 diff）
  importance     REAL NOT NULL DEFAULT 0.5, -- v12：0~1，零模型算；只在同分时决定注入先后
  project_raw    TEXT,                      -- v14（B0）：归一化前的 project 原值（NULL = 未回填）
  quote          TEXT NOT NULL DEFAULT '',  -- v18：来源引文（逐字，≤200 rune）—— accept 时核验它出自来源会话
  verified_at    INTEGER NOT NULL DEFAULT 0, -- v18：上次核验通过的时间（0 = 未核验）
  source_foreign INTEGER NOT NULL DEFAULT 0  -- v19：来源会话在**别的机器**上（跨机同步来的结论）。
                                             -- 它不算 orphan：来源不在本机是设计使然（sync 只搬结论层）
);
CREATE INDEX ix_notes_project_state ON notes(project, state, updated_at DESC);

CREATE VIRTUAL TABLE notes_fts USING fts5(
  text, content='notes', content_rowid='id', tokenize="unicode61 remove_diacritics 2"
);
-- 中文主通道：unicode61 把连续汉字当一个 token（"清理缓存" ≠ "清理"），
-- 两字滑窗预切后 "清理" 才能直接命中一个 token。与 session_queries_cjk 同一套做法。
CREATE VIRTUAL TABLE notes_cjk USING fts5(
  text_bigram, content='notes', content_rowid='id', tokenize="unicode61 remove_diacritics 0"
);
-- notes 需完整的 insert/delete/update 三触发器（人工编辑会改 text），两张 FTS 同步维护
CREATE TRIGGER notes_ai AFTER INSERT ON notes BEGIN
  INSERT INTO notes_fts(rowid, text) VALUES (new.id, new.text);
  INSERT INTO notes_cjk(rowid, text_bigram) VALUES (new.id, new.text_bigram);
END;
CREATE TRIGGER notes_ad AFTER DELETE ON notes BEGIN
  INSERT INTO notes_fts(notes_fts, rowid, text) VALUES ('delete', old.id, old.text);
  INSERT INTO notes_cjk(notes_cjk, rowid, text_bigram) VALUES ('delete', old.id, old.text_bigram);
END;
CREATE TRIGGER notes_au AFTER UPDATE OF text, text_bigram ON notes BEGIN
  INSERT INTO notes_fts(notes_fts, rowid, text) VALUES ('delete', old.id, old.text);
  INSERT INTO notes_cjk(notes_cjk, rowid, text_bigram) VALUES ('delete', old.id, old.text_bigram);
  INSERT INTO notes_fts(rowid, text) VALUES (new.id, new.text);
  INSERT INTO notes_cjk(rowid, text_bigram) VALUES (new.id, new.text_bigram);
END;

-- ============ 同步墓碑（P5①：删除跨机传播） ============
--
-- 为什么要有（2026-12-31 规划 P5①）：sync 是「只增不删」的，A 上 `note rm` 删掉的结论
-- 下一次从 C 导回来就复活了 —— 删除在跨机之间等于没发生。墓碑行记下**认领键**
-- （project + kind + 正文 hash，与笔记导入认领同一个口径）+ 删除时间：`sync export` 把它
-- 带出去，对端 import 见到它就删本地同条 / 后续同认领键的笔记不再新增（不复活、不新增）。
--
-- 为什么表名不带 `tombstones`：那个名字是 squash 前的历史死表名，还在
-- `cmd/mnemo/db.go` 的 deadTables 与 `internal/store/migrate_test.go` 的死表断言里
-- （`mnemo db compact` 会把它 DROP 掉、`TestSchemaFresh` 断言它不存在）——
-- 沿用会让新表被当成遗留垃圾清掉，所以叫 `sync_tombstones`。
CREATE TABLE IF NOT EXISTS sync_tombstones (
  project    TEXT NOT NULL,                 -- 认领键①：notes.project（AddNote 归一化后的值）
  kind       TEXT NOT NULL,                 -- 认领键②：notes.kind
  text       TEXT NOT NULL,                 -- 恒 ''（P5①：被删正文不入库，写/清两路都只落 text_hash）；认领键③=text_hash=Hash(Normalize(text))
  text_hash  TEXT NOT NULL,                 -- Hash(Normalize(text))：跨机比对判据（PRIMARY KEY 用它，不用 text）
  deleted_at INTEGER NOT NULL,              -- 删除时刻（ms）；export --since 按它切
  PRIMARY KEY (project, kind, text_hash)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ix_sync_tombstones_at ON sync_tombstones(deleted_at);

-- ============ 观测：注入记账（反馈闭环的原料，见 internal/store/feedback.go） ============
CREATE TABLE inject_log (
  id           INTEGER PRIMARY KEY,
  session_id   TEXT,
  ts           INTEGER NOT NULL,
  hook         TEXT NOT NULL,               -- session_start | pre_compact | tool_result
  bytes        INTEGER NOT NULL,
  items_json   TEXT                         -- 注入了哪些条目（用于"为什么"面板）
);
-- InjectSeqFor 每轮注入按 session 计数（`#m:<sid>:<seq>`）；没这条索引 COUNT(*) 会全表扫。
-- 存量库（v26）由 adopt.go 的 ensureInjectLogSessionIndex 幂等补建（同名索引 → no-op）。
CREATE INDEX IF NOT EXISTS ix_inject_log_session ON inject_log(session_id);

CREATE TABLE query_log (
  id         INTEGER PRIMARY KEY,
  ts         INTEGER NOT NULL,
  mode       TEXT NOT NULL,
  q          TEXT,
  project    TEXT,
  result_n   INTEGER,
  bytes      INTEGER,
  latency_ms INTEGER,
  score_json TEXT,                          -- 三路原始分数与 RRF 排名（GUI 分解视图）
  picked_ids TEXT,
  -- v21：这次查询从哪儿进来（cli / mcp / hook / skill）。空串 = v21 之前的行。
  -- 为什么必须记（2026-12-06）：近 14 天 inject 767 次 vs recall 22 次，看着像"模型从不主动查"，
  -- 但 MCP 与 skill 都走同一条 recall 路径 —— 不记入口，"没人用"和"没用对人"分不开。
  entrance   TEXT NOT NULL DEFAULT '',
  -- v24：探针输入预过滤的原因码（punct_only / code_dump / command_line / task_template /
  -- path_ref / payload）。空串 = 这次查询真的发出去了；非空 = mode='inject_skip' 的留痕行。
  skip_reason TEXT NOT NULL DEFAULT '',
  -- v27：被 minScore/预算裁剪的近失候选（脱敏：只存 [{sid,score}]，不含正文；cap 5 条/轮）。
  near_miss   TEXT NOT NULL DEFAULT '',
  -- v27：回声抑制挡下的候选条数（只记数量不记原文，供影子对账）。
  echo_blocked INTEGER NOT NULL DEFAULT 0
);

-- v27：per-note 使用表（uptake 回流的数据层，shadow 零行为）。
-- 近 30 天窗口由 maintain 落 feedback 时重算（见 internal/store/feedback.go 的 rebuildNoteUsage）；
-- 采纳判定复用 feedback adopt 的漏斗逻辑，不另写一份。
CREATE TABLE IF NOT EXISTS note_usage (
  note_id        INTEGER PRIMARY KEY,
  injected_30d   INTEGER NOT NULL DEFAULT 0,
  adopted_30d    INTEGER NOT NULL DEFAULT 0,
  last_adopted_at INTEGER NOT NULL DEFAULT 0,
  updated_at     INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE pages (
  id              INTEGER PRIMARY KEY,
  project         TEXT NOT NULL,
  folder          TEXT NOT NULL DEFAULT '/',
  slug            TEXT NOT NULL,
  question        TEXT NOT NULL,            -- "这个项目的构建/测试惯例是什么"
  content_md      TEXT NOT NULL,
  keywords        TEXT NOT NULL DEFAULT '', -- 人写关键词（召回用；question 往往太长）
  source          TEXT NOT NULL DEFAULT 'manual', -- manual|cluster|model（cluster 不参与召回打分）
  text_bigram     TEXT,                     -- 中文 bigram 预切（Go 侧写，与 notes 同一套）
  revision        INTEGER NOT NULL DEFAULT 1,
  pinned          INTEGER NOT NULL DEFAULT 0,   -- 1 = 人工编辑，模型只能提 pending
  model           TEXT,
  updated_at      INTEGER NOT NULL,
  stale           INTEGER NOT NULL DEFAULT 0,
  last_error      TEXT
);
CREATE UNIQUE INDEX ux_pages ON pages(project, folder, slug);
CREATE VIRTUAL TABLE pages_fts USING fts5(
  question, content_md, keywords, text_bigram,
  content='pages', content_rowid='id', tokenize="unicode61 remove_diacritics 0"
);
DROP TRIGGER IF EXISTS pages_ai;
DROP TRIGGER IF EXISTS pages_ad;
DROP TRIGGER IF EXISTS pages_au;
CREATE TRIGGER pages_ai AFTER INSERT ON pages BEGIN
  INSERT INTO pages_fts(rowid, question, content_md, keywords, text_bigram)
    VALUES (new.id, new.question, new.content_md, new.keywords, new.text_bigram);
END;
CREATE TRIGGER pages_ad AFTER DELETE ON pages BEGIN
  INSERT INTO pages_fts(pages_fts, rowid, question, content_md, keywords, text_bigram)
    VALUES ('delete', old.id, old.question, old.content_md, old.keywords, old.text_bigram);
END;
CREATE TRIGGER pages_au AFTER UPDATE OF question, content_md, keywords, text_bigram ON pages BEGIN
  INSERT INTO pages_fts(pages_fts, rowid, question, content_md, keywords, text_bigram)
    VALUES ('delete', old.id, old.question, old.content_md, old.keywords, old.text_bigram);
  INSERT INTO pages_fts(rowid, question, content_md, keywords, text_bigram)
    VALUES (new.id, new.question, new.content_md, new.keywords, new.text_bigram);
END;

-- 页的成员会话：页之所以是页，是因为它能下钻到原始会话（伪页做不到，§26 实测零收益）
CREATE TABLE IF NOT EXISTS page_sessions (
  page_id    INTEGER NOT NULL,
  session_id TEXT NOT NULL,
  weight     REAL NOT NULL DEFAULT 1,
  PRIMARY KEY (page_id, session_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS page_sessions_session ON page_sessions(session_id);

CREATE TABLE page_revisions (
  id         INTEGER PRIMARY KEY,
  page_id    INTEGER NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
  revision   INTEGER NOT NULL,
  content_md TEXT NOT NULL,
  author     TEXT NOT NULL,                 -- human | model:<name>
  created_at INTEGER NOT NULL
);

-- ============ 可选向量层 ============
-- 注意：换模型/池化/维度/量化 ⇒ 整表重建（同维度 ≠ 同向量空间）
CREATE TABLE embeddings (
  chunk_kind TEXT NOT NULL,                 -- event|note|fact|page
  chunk_id   INTEGER NOT NULL,
  model      TEXT NOT NULL,
  dim        INTEGER NOT NULL,
  vec        BLOB NOT NULL,                 -- float32[] 或 int8[]
  PRIMARY KEY (chunk_kind, chunk_id, model)
) WITHOUT ROWID;
-- 若启用 sqlite-vec 扩展则改用 vec0 虚表；否则 Go 内暴力余弦（<10万 chunk 足够）

-- 若启用 sqlite-vec 扩展则改用 vec0 虚表；否则 Go 内暴力余弦（<10万 chunk 足够）

-- ============ 视图 ============
-- 只剩一张：v_source_health（health.go 的"采集源健康度"在用它）。
-- 2026-11-26 删掉 v_cost_by_day / v_jobs_pending：它们的底表 llm_calls / jobs 在 squash 时
-- 就被删了（零引用死表），视图却留下 —— 平时没人查所以不报错，但一旦有 DDL 要重解析 schema
-- （比如 v4 的 ALTER TABLE … DROP COLUMN），SQLite 才发现它们是坏的，迁移直接失败。
CREATE VIEW v_source_health AS
SELECT s.id, s.enabled,
       COALESCE(s.last_ok_at, 0) AS last_ok_at,
       (strftime('%s','now')*1000 - COALESCE(s.last_ok_at,0)) AS age_ms,
       s.last_error,
       (SELECT COUNT(*) FROM sessions x WHERE x.source_id = s.id) AS sessions
FROM sources s;

-- ============ Doc2Query 离线合成问 ============
CREATE TABLE session_queries (
  id         INTEGER PRIMARY KEY,
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  q          TEXT NOT NULL,              -- 合成问原文
  q_norm     TEXT NOT NULL,              -- 归一化（FTS unicode61 路）
  q_bigram   TEXT,                       -- CJK bigram 预切（中文主通道）
  source     TEXT NOT NULL DEFAULT 'doc2query',
  model      TEXT,                       -- 哪次离线生成用的什么模型（可追溯，运行时不用）
  created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX ux_session_queries ON session_queries(session_id, q_norm);
CREATE INDEX ix_session_queries_session ON session_queries(session_id);

CREATE VIRTUAL TABLE session_queries_fts USING fts5(
  q_norm, content='session_queries', content_rowid='id',
  tokenize="unicode61 remove_diacritics 2"
);
CREATE VIRTUAL TABLE session_queries_cjk USING fts5(
  q_bigram, content='session_queries', content_rowid='id',
  tokenize="unicode61 remove_diacritics 0"
);

CREATE TRIGGER session_queries_ai AFTER INSERT ON session_queries BEGIN
  INSERT INTO session_queries_fts(rowid, q_norm) VALUES (new.id, new.q_norm);
  INSERT INTO session_queries_cjk(rowid, q_bigram) VALUES (new.id, new.q_bigram);
END;
CREATE TRIGGER session_queries_ad AFTER DELETE ON session_queries BEGIN
  INSERT INTO session_queries_fts(session_queries_fts, rowid, q_norm) VALUES ('delete', old.id, old.q_norm);
  INSERT INTO session_queries_cjk(session_queries_cjk, rowid, q_bigram) VALUES ('delete', old.id, old.q_bigram);
END;
CREATE TRIGGER session_queries_au AFTER UPDATE OF q_norm, q_bigram ON session_queries BEGIN
  INSERT INTO session_queries_fts(session_queries_fts, rowid, q_norm) VALUES ('delete', old.id, old.q_norm);
  INSERT INTO session_queries_cjk(session_queries_cjk, rowid, q_bigram) VALUES ('delete', old.id, old.q_bigram);
  INSERT INTO session_queries_fts(rowid, q_norm) VALUES (new.id, new.q_norm);
  INSERT INTO session_queries_cjk(rowid, q_bigram) VALUES (new.id, new.q_bigram);
END;

-- ============ pro 档向量层（会话多段向量） ============
-- 不复用上面的 embeddings 骨架：那张表按 chunk_id 整数键设计，会话 id 是 TEXT uuid。
-- 一个会话有多段向量（title / ask / answer），召回时按会话取最大余弦。
CREATE TABLE session_vectors (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seg        TEXT NOT NULL,
  model      TEXT NOT NULL,
  dim        INTEGER NOT NULL,
  vec        BLOB NOT NULL,
  built_at   INTEGER NOT NULL,
  PRIMARY KEY (session_id, seg)
) WITHOUT ROWID;

-- ============ 会话级伪文档（v7 → v11 已整段删除） ============
-- session_docs + 两张 FTS 服务的是"会话级伪文档"通道（实测零收益，§24）与
-- "抽取式伪页"（§26 零收益）。两者都在 v11 删除，连同表一起。

-- ============ 外部文档层（v12：默认关/零模型/可删） ============
--
-- 定位（见 docs/外部文档层.md 与 Plan/22-记忆系统开源/mnemo-外部文档层-方案A.md）：
--   doc 是外部资料，note 是结论，page 是一段过程。三者边界不能糊。
--
-- 三条硬约束（缺一条就不做）：
--   1. **默认关**：没开就一分钱不花、一个字节不进提示（召回权重默认 0，注入不读 doc 层）；
--   2. **零模型**：base 档可用（FTS + bigram + 路径/标题加权），向量只是 pro 可选加速；
--   3. **可删**：两张表 + 一个命令，删掉不影响会话记忆（与 v11 删通道同一纪律）。
--
-- 为什么不自建 AST 切片：AST 要按语言各写一套，收益只在"函数级切片"这一项；
-- 先按"标题/空行"切成 400~1200 字节的段，用 docs-20 评测集说话，不够再上。

CREATE TABLE IF NOT EXISTS docs (
  id         INTEGER PRIMARY KEY,
  root       TEXT NOT NULL,                    -- 索引根（绝对路径）
  rel        TEXT NOT NULL,                    -- 相对路径
  lang       TEXT NOT NULL DEFAULT '',         -- 扩展名推断（md/go/py/…，检索时当弱信号）
  bytes      INTEGER NOT NULL,
  mtime      INTEGER NOT NULL,                 -- mtime + size 一起当"没变"的判据
  updated_at INTEGER NOT NULL,
  UNIQUE(root, rel)
);

CREATE TABLE IF NOT EXISTS doc_chunks (
  id          INTEGER PRIMARY KEY,
  doc_id      INTEGER NOT NULL REFERENCES docs(id) ON DELETE CASCADE,
  line_from   INTEGER NOT NULL,                -- 1-based：回答"在哪一行"
  line_to     INTEGER NOT NULL,
  text        TEXT NOT NULL,
  text_bigram TEXT,                            -- 中文 bigram（与 notes/pages 同一套）
  -- v14（A1）：heading = 该段所属的标题链面包屑（"§2.3 › 打分口径"），FTS 里当独立列给高权重，
  -- 治"目录页抢答"与"哪一节讲过 X"；text_rel = 文件相对路径，FTS 独立列，答"按文件名问"。
  -- 两者都是派生数据（下次 `mnemo doc index` 重建即得），空值不影响正文检索。
  heading     TEXT NOT NULL DEFAULT '',
  text_rel    TEXT NOT NULL DEFAULT '',
  built_at    INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS ix_doc_chunks_doc ON doc_chunks(doc_id);

CREATE VIRTUAL TABLE IF NOT EXISTS doc_chunks_fts USING fts5(
  heading, text, text_rel, text_bigram, content='doc_chunks', content_rowid='id',
  tokenize="unicode61 remove_diacritics 0"
);

DROP TRIGGER IF EXISTS doc_chunks_ai;
DROP TRIGGER IF EXISTS doc_chunks_ad;
CREATE TRIGGER doc_chunks_ai AFTER INSERT ON doc_chunks BEGIN
  INSERT INTO doc_chunks_fts(rowid, heading, text, text_rel, text_bigram)
    VALUES (new.id, new.heading, new.text, new.text_rel, new.text_bigram);
END;
CREATE TRIGGER doc_chunks_ad AFTER DELETE ON doc_chunks BEGIN
  INSERT INTO doc_chunks_fts(doc_chunks_fts, rowid, heading, text, text_rel, text_bigram)
    VALUES ('delete', old.id, old.heading, old.text, old.text_rel, old.text_bigram);
END;
-- 与 events/notes/pages 同一条教训：external content 的 FTS5 必须有 UPDATE 触发器，
-- 否则改文本（`mnemo redact --apply` 打码存量凭据）后索引与表不一致 —— 明文还在索引里。
DROP TRIGGER IF EXISTS doc_chunks_au;
CREATE TRIGGER doc_chunks_au AFTER UPDATE OF heading, text, text_rel, text_bigram ON doc_chunks BEGIN
  INSERT INTO doc_chunks_fts(doc_chunks_fts, rowid, heading, text, text_rel, text_bigram)
    VALUES ('delete', old.id, old.heading, old.text, old.text_rel, old.text_bigram);
  INSERT INTO doc_chunks_fts(rowid, heading, text, text_rel, text_bigram)
    VALUES (new.id, new.heading, new.text, new.text_rel, new.text_bigram);
END;


-- ============ 会话卡（cards）—— 会话级召回单元 ============
-- 零模型从 events/sessions 算出来的"一眼摘要"：title + 结论 + 文件 + 命令。
CREATE TABLE IF NOT EXISTS cards (
  id          INTEGER PRIMARY KEY,
  session_id  TEXT NOT NULL UNIQUE REFERENCES sessions(id) ON DELETE CASCADE,
  project     TEXT NOT NULL DEFAULT '',
  title       TEXT NOT NULL DEFAULT '',
  digest      TEXT NOT NULL DEFAULT '',
  -- lead 注入首屏那一句（只服务 cardLine 的 120 rune 窗口；不进 FTS、不参与召回）
  lead        TEXT NOT NULL DEFAULT '',
  keywords    TEXT NOT NULL DEFAULT '',
  text        TEXT NOT NULL,
  text_bigram TEXT NOT NULL,
  events_n    INTEGER NOT NULL DEFAULT 0,
  last_event  INTEGER NOT NULL DEFAULT 0,
  ts          INTEGER NOT NULL,
  built_at    INTEGER NOT NULL,
  project_raw TEXT                         -- v14（B0）：归一化前的 project 原值（NULL = 未回填）
);
-- ============ 会话标题伪文档（session_titles）—— v9 ============
-- 复述类召回的第三条路：只放**标题**（+ bigram），不塞 digest/keywords/正文 ——
-- 实测塞得越多 idf 越钝、复述越差（见 schema_v9.sql 顶部）。
CREATE TABLE IF NOT EXISTS session_titles (
  session_id   TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  title        TEXT NOT NULL DEFAULT '',
  title_bigram TEXT NOT NULL DEFAULT '',
  built_at     INTEGER NOT NULL DEFAULT 0
);
CREATE VIRTUAL TABLE IF NOT EXISTS session_titles_fts USING fts5(
  title, title_bigram, content='session_titles', content_rowid='rowid',
  tokenize="unicode61 remove_diacritics 0"
);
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

CREATE INDEX IF NOT EXISTS ix_cards_project ON cards(project, ts DESC);
CREATE INDEX IF NOT EXISTS ix_cards_last_event ON cards(last_event);
CREATE VIRTUAL TABLE IF NOT EXISTS cards_fts USING fts5(
  text, text_bigram, content='cards', content_rowid='id',
  tokenize="unicode61 remove_diacritics 0"
);
DROP TRIGGER IF EXISTS cards_ai;
DROP TRIGGER IF EXISTS cards_ad;
DROP TRIGGER IF EXISTS cards_au;
CREATE TRIGGER cards_ai AFTER INSERT ON cards BEGIN
  INSERT INTO cards_fts(rowid, text, text_bigram) VALUES (new.id, new.text, new.text_bigram);
END;
CREATE TRIGGER cards_ad AFTER DELETE ON cards BEGIN
  INSERT INTO cards_fts(cards_fts, rowid, text, text_bigram) VALUES ('delete', old.id, old.text, old.text_bigram);
END;
CREATE TRIGGER cards_au AFTER UPDATE ON cards BEGIN
  INSERT INTO cards_fts(cards_fts, rowid, text, text_bigram) VALUES ('delete', old.id, old.text, old.text_bigram);
  INSERT INTO cards_fts(rowid, text, text_bigram) VALUES (new.id, new.text, new.text_bigram);
END;

-- ============ 评测成绩落库（doctor 拿它和现状对照） ============
CREATE TABLE IF NOT EXISTS bench_results (
  id          INTEGER PRIMARY KEY,
  set_path    TEXT NOT NULL,
  kind        TEXT NOT NULL,
  n           INTEGER NOT NULL,
  hit1        INTEGER NOT NULL,
  hit3        INTEGER NOT NULL,
  hit8        INTEGER NOT NULL,
  mrr         REAL NOT NULL,
  fp          INTEGER NOT NULL,
  p50_ms      INTEGER NOT NULL,
  p95_ms      INTEGER NOT NULL,
  tier        TEXT NOT NULL DEFAULT 'base',
  mode        TEXT,
  sessions_at INTEGER NOT NULL,
  created_at  INTEGER NOT NULL,
  r8          REAL, -- v16：多证据覆盖率；单真值集为 NULL（分母 0 不是 0 分）
  project     TEXT NOT NULL DEFAULT '', -- v17：跑评测时的 project 口径（线上= cwd 名；空 = 旧 bench 口径）
  -- v20：成绩归因三件套。空串 = v20 之前的旧行（不可归因、不作地板），
  -- 复盘时这三列回答的是"谁跑的（版本/commit）· 跑在哪（快照）· 存在哪一行（bin_path）"。
  mnemo_version TEXT NOT NULL DEFAULT '',
  build_commit  TEXT NOT NULL DEFAULT '',
  bin_path      TEXT NOT NULL DEFAULT '',
  db_snapshot   TEXT NOT NULL DEFAULT '',
  -- v23：重排通道的在/不在与降级次数。空串 = v23 之前的旧行（重排口径不可归因）。
  -- 以前只能靠猜：外部基准 LME −5 @1、LoCoMo +159 @1 事后谁也说不清当时开没开（纪律③）。
  rerank_state    TEXT NOT NULL DEFAULT '',
  rerank_degraded INTEGER NOT NULL DEFAULT 0,
  -- v25：这次评测用的 embedding 模型口径（与 db_snapshot 一起构成代次键）。
  -- 空串 = v25 之前的旧行、base 档（不调模型）或当时没配 embed_model（不可归因）。
  embed_model   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS ix_bench_results_set ON bench_results(set_path, tier);

-- 深挖重排的离线缓存（v10）：键是 (查询, 候选集)，库一增量索引就自动失效。
-- 只是缓存：DROP 掉最多让下一次 deep 慢 16 s（见 schema_v10.sql 的说明）。
CREATE TABLE IF NOT EXISTS deep_cache (
  qhash     TEXT NOT NULL,
  cand_hash TEXT NOT NULL,
  q_norm    TEXT NOT NULL DEFAULT '',
  ranked    TEXT NOT NULL,
  model     TEXT NOT NULL DEFAULT '',
  built_at  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (qhash, cand_hash)
);
CREATE INDEX IF NOT EXISTS ix_deep_cache_built ON deep_cache(built_at);

-- 事实层（v11）：同 (project, subject) 的新事实会取代旧事实（superseded）。
-- 与 notes 的分工见 schema_v11.sql 顶部；不建 FTS（只有几百条，reflect 里按重合度排）。
CREATE TABLE IF NOT EXISTS facts (
  id            INTEGER PRIMARY KEY,
  project       TEXT NOT NULL DEFAULT '',
  subject       TEXT NOT NULL,
  subject_raw   TEXT NOT NULL DEFAULT '',
  claim         TEXT NOT NULL,
  state         TEXT NOT NULL DEFAULT 'active',
  session_id    TEXT,
  event_ids     TEXT NOT NULL DEFAULT '',
  superseded_by INTEGER,
  built_at      INTEGER NOT NULL DEFAULT 0,
  model         TEXT NOT NULL DEFAULT '',
  -- 双时间轴（v12）：valid_at = 事实成立时间，invalid_at = 失效时间（0 = 仍有效）。
  -- 有它才能回答"三月份的时候这个决定是什么"——superseded 只说"现在不是它"，说不出区间。
  valid_at      INTEGER NOT NULL DEFAULT 0,
  invalid_at    INTEGER NOT NULL DEFAULT 0,
  -- v14（B0）：归一化前的 project 原值。NULL = 没回填过；'' = 原值就是空串。
  -- 写路径没走 Normalize 是**现存缺陷**（项目偏向失效），回填是独立命令，--revert 靠这列读回。
  project_raw   TEXT
);
CREATE INDEX IF NOT EXISTS ix_facts_key ON facts(project, subject, state);
CREATE INDEX IF NOT EXISTS ix_facts_session ON facts(session_id);
CREATE INDEX IF NOT EXISTS ix_facts_window ON facts(project, subject, valid_at, invalid_at);

-- 笔记之间的边（v12）：零模型算（bigram 重合 + 同项目/同 kind 加权），
-- 建在维护期批量。**默认不参与召回** —— 先让通道存在，涨分不涨分要拿八套集量。
--
-- v15：关系提到写路径（Plan/22-记忆系统开源/mnemo-关系当一等公民-写时声明-方案.md）。
--   origin 把「声明出来的边」和「算出来的边」分开 —— 声明边不被 `note links --build` 清掉，
--          也不被模型判定覆盖；evidence 对 declared 边必填（没有证据的声明一律拒收）。
CREATE TABLE IF NOT EXISTS note_links (
  src       INTEGER NOT NULL,
  dst       INTEGER NOT NULL,
  kind      TEXT NOT NULL DEFAULT 'related',  -- supersedes|contradicts|depends_on|derived_from|related|duplicates|compatible
  weight    REAL NOT NULL DEFAULT 0,
  built_at  INTEGER NOT NULL DEFAULT 0,
  origin    TEXT NOT NULL DEFAULT 'lexical',  -- declared | judged | lexical
  evidence  TEXT NOT NULL DEFAULT '',         -- declared 边必填：原文片段 / note:<id> / <session>#<turn>
  why       TEXT NOT NULL DEFAULT '',         -- 一行理由（显示用）
  stale     INTEGER NOT NULL DEFAULT 0,       -- 1 = 目标笔记已失效（被取代/拒绝/删除），不进召回
  PRIMARY KEY (src, dst, kind)
);
CREATE INDEX IF NOT EXISTS ix_note_links_dst ON note_links(dst, weight DESC);
-- 声明边的审计/统计走这条（`note rels <id>`、覆盖率过门都靠它）
CREATE INDEX IF NOT EXISTS ix_note_links_origin ON note_links(origin, kind);

-- ============ 实体与关系层（v14：表先建、数据后填） ============
--
-- 定位（见 Plan/22-记忆系统开源/mnemo-文档语义检索与实体关系-方案.md §3）：
--   `entities` 是字面实体的去重表，`entity_mentions` 是"哪条笔记/事实/段落提过它"，
--   `relations` 是带类型与证据的边。三者都是**派生数据**：
--   不进 `sync`（对端自己重建）、也不进 `export --md`（结论层只导笔记/页/事实）。
--
-- 体量口径（v1 抽取规则在真库上跑过）：6706 个单位 → 3861 提及 / 1304 distinct ≈ 0.5 MB。
-- 需求侧仍是 0 条实体类查询（168 条注入查询里端口 0、配置键 0），所以读取端（`mnemo ent`）
-- 默认不进 MCP 主面 —— 632 B 是硬预算。

CREATE TABLE IF NOT EXISTS entities (
  id         INTEGER PRIMARY KEY,
  kind       TEXT NOT NULL,                -- env | cmd | pkg | path | port | model
  key        TEXT NOT NULL,                -- 字面量（给人看的形态）
  norm       TEXT NOT NULL,                -- 归一化（去 -/_、小写）；B2 的模型只回字面 key，靠它对账
  first_ts   INTEGER,
  last_ts    INTEGER,
  n_mentions INTEGER NOT NULL DEFAULT 0,
  UNIQUE(kind, norm)
);

-- 提及：同一条源被抽多次不产生重复行（主键就是幂等键）。
CREATE TABLE IF NOT EXISTS entity_mentions (
  entity_id  INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
  src_kind   TEXT NOT NULL,                -- note | fact | doc_chunk
  src_id     INTEGER NOT NULL,
  project    TEXT,
  session_id TEXT,
  ts         INTEGER,
  snippet    TEXT,                         -- 命中处前后 60 字
  PRIMARY KEY (src_kind, src_id, entity_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ix_mentions_ent ON entity_mentions(entity_id);

-- 带类型的关系：closed set（depends_on | replaced_by | runs_on | caused_by）+ B1.5 的无类型边
-- （involves | co_occurs，source='rule'）。evidence 是 event id 且必填：
-- 没证据的边一律拒收（B2 的第一条验收就是"假批处理必须失败"）。
CREATE TABLE IF NOT EXISTS relations (
  src        INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
  dst        INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL,
  evidence   INTEGER NOT NULL,
  session_id TEXT NOT NULL,
  project    TEXT NOT NULL,
  source     TEXT NOT NULL,                -- llm | rule
  ts         INTEGER NOT NULL,
  PRIMARY KEY (src, dst, kind, evidence)
) WITHOUT ROWID;

-- ============ 版本与初始元信息（未发布前 squash 过一次） ============
-- v2（2026-11-25）：events_trgm 只索引「≤500 字符 ∪ kind='tool_result'」（0 召回损失，省 101 MB）。
-- v26（2026-12-31）：谓词再扩成「≤500 字符 ∪ kind IN ('tool_result','summary')」—— 否则超 500 字的压缩摘要永远不进子串路（静默不可召回）。
--                    Go 侧口径只有一份：`trgmWhere()`（schema.go），schema.sql 里的触发器文本由 triggerSQL 测试钉住一致性。
-- v3（2026-11-25）：events_trgm 改 detail=column（不存位置，再省 96 MB），查询侧改用
--                   "三元组 AND + instr 逐字校验"。老库分别走 schema_v2.sql / schema_v3.sql。
-- v10（2026-11-28）：加 deep_cache（深挖重排的离线缓存）。
-- v11（2026-11-28）：加 facts（事实层：同 subject 的新事实取代旧事实）。
-- v12（2026-11-28）：facts 双时间轴（valid_at/invalid_at）+ note_links（笔记之间的边）+ notes.importance。
-- v13（2026-11-29）：sessions.facts_at（事实层"这轮跑过了"，抽出 0 条也算 —— 防队列空转）。
-- v14（2026-11-29，v0.1.0 之后第一版）：doc_chunks.heading/text_rel + doc_chunks_fts 重建（A1）、
--                   entities/entity_mentions（B1）、relations（B2，空表）、
--                   facts/notes/cards.project_raw（B0 回滚列）。只加结构，不改数据。
-- v15（2026-11-30）：note_links.origin/evidence/why/stale（关系提到写路径：声明边与计算边分治）。
PRAGMA user_version = 27;
INSERT INTO meta(key, value) VALUES
  ('schema_version', '27'),
  ('text_norm_version', '6'),
  ('tier', 'base'),
  ('created_at', CAST(strftime('%s','now') AS INTEGER) * 1000)
ON CONFLICT(key) DO NOTHING;
