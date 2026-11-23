-- schema_v8.sql —— v7 → v8 迁移（2026-11-27）
--
-- 给 `cards` 加一列 `lead`：**注入首屏那一句**，与 `digest`（结论段，给 reflect 摘要/页/人读）分开。
--
-- 为什么分开（docs/bench-tuning.md §76/§82）：
--   · `digest` 的结论段现在是"末尾两条回复首行 + 一句最像结论的"（§76），
--     它服务读整段的消费者（reflect 摘要、模型写页的材料）；
--   · 注入只读前 120 rune（`cardLine`），所以**谁占首屏**决定它能不能命中事实。
--     把"首屏选哪句"做成独立一列，策略就能单独量、单独回滚，不必牵动 digest。
--
-- ⚠️ 加列本身在 Go 里做（`store.ensureCardLead`）：SQLite 没有 `ADD COLUMN IF NOT EXISTS`，
-- 而测试会用"当前 schema.sql 建库 → 把 user_version 退回去"的方式模拟老库，
-- 写成纯 SQL 就会在那种库上撞 `duplicate column name: lead`。
-- 派生列：`mnemo card build --rebuild` 可整体重算；不进 cards_fts（召回口径一个字不动）。

UPDATE meta SET value = '8' WHERE key = 'schema_version';

PRAGMA user_version = 8;
