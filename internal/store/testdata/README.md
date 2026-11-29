# internal/store/testdata

测试夹具，只放**历史发布版的建库脚本原文**。

| 文件 | 来源 | 用途 |
|---|---|---|
| `schema_v8_release.sql` | 标签 `v0.1.0-rc2` 的 `internal/store/schema.sql`（`SchemaVersion = 8`） | `migrate_release_test.go`：造一个真实发布版老库，验证升级到最新版后数据还在、对象齐、与空库一致 |
| `schema_v13_release.sql` | 标签 `v0.1.0` 的 `internal/store/schema.sql`（`SchemaVersion = 13`） | 同上，但走**用户真实起点**：v0.1.0 发布后第一次改 schema（v14）就得从这个库升上去（v8 那条链是开发者的路径，一次跳 6 版） |

规矩：

- **只增不改**：已发布的脚本是历史事实，改它等于改测试的真值。要加新起点，就再加一份 `schema_vN_release.sql` 与对应 testdata（取 tag 原文，`git show <tag>:internal/store/schema.sql`）。
- 脚本里自带 `PRAGMA user_version = N`，测试靠它判断 fixture 与常量是否对得上。
- 每发一版（`vX.Y.Z`）就补一份本版原文：**用户手上的库就是这一版**，下一个迁移必须从它开始验证。
