# 变更记录

只记**用户看得见**的变化：新增能力、口径变化、破坏性改动。内部重构、调参过程、
被否决的实验不写在这里（它们在各文档与 `bench-tuning.md`）。

> **更早的逐条记录不在仓库里**：`v0.5.5` 及之前 15 版的全文（含每次实验、口径修正与负结果）
> 存在本机 `.backups/CHANGELOG-完整-20261209.md` —— 它从真实语料里量出来，带本机路径、会话标题与
> 题面片段，不随仓库发布。本文件只留最近三版的条目，更早的折成下文的「历史版本一览」。

## 未发布（待发版）· 2026-12-28

- **`mnemo archive`（失效结论归档）**：把久未动的失效结论从主表挪进归档文件（默认 updated_at 早于 180 天、
  主表留最近 50 条，可用 `--days`/`--keep` 或 `MNEMO_ARCHIVE_DAYS`/`MNEMO_ARCHIVE_KEEP` 调）；
  **默认只 dry-run**，`--apply` 才真归档。归档文件带声明边与 sha256 校验行，`--restore <文件>` 恢复
  （没有校验行的旧归档要显式 `--allow-legacy`）；`doctor` 会对可归档候选告警。
- **`beam-long-30` 评测集入册**：长程会话取真值（`scripts/gen-beam-long.py`，默认只取最老的一半会话；
  软删会话不进真值），评测集白名单 9 → 10 套，`docs/实测与基线.md` 已按 10 套 × 2 档重钉。
- **schema v25**：`bench_results.embed_model` 归位正式迁移（schema.sql 加列 + `ensureColumns` 清单 + 版本 25），
  去掉写路径的临时补列；存量库打开时自动补列，旧行该列为空串（不可归因）。
- **换 embedding 模型成为受支持选项**：`docs/实测与基线.md` 新增「换 embedding 模型 runbook」
  （四层重建顺序、4B/8B 预估表、`mnemo model test vector-embed` 实测步骤、超时阈值复核）；
  本机仍维持 `Qwen3-Embedding-0.6B`。
- **会话向量 int8 化**（对齐 doc 段/fact 层的 `int8 × scale`：`[4B scale][dim B int8]`）：
  1024 维 × 17k 段常驻从 ≈67 MB 降到 ≈17 MB；旧 f32 行仍可读（进内存折成 int8，读不变、写变）；
  `mnemo vector stats` 新增编码形态与常驻占用输出。
- **截断缺陷修复**：`LoadVectorsByBytes` 原本按主键序保留前缀 —— 64 MB 预算下静默丢掉**最新**的
  859 段（还是半截会话）。现改为按会话新旧保留最新、以会话为单位整段截断，`doctor` 报覆盖率/丢弃量。
- **换模型/混模型不再静默**：`LoadVectors` 见 `model` 列不唯一即返回明确错误（宁可向量路整条关掉，
  也不拿两个空间的向量算余弦）；`doctor` 新增四条告警：`embed_model` ≠ 库内模型、表内混着多个模型、
  旧 f32 段未迁移、64 MB 预算超限；`vector build --rebuild` 在会话路径上真正生效。
- **升级提醒**：会话向量编码变了，0.6B 用户建议跑一次 `mnemo vector build --rebuild`（本机 17k 段 ≈35 min，
  离线）；跑完前 `doctor` 会提示「还有 N 段旧 f32 未迁成 int8」。

## v0.5.17 · 2026-12-26

发布说明：`docs/releases/v0.5.17.md`。**schema 仍为 v24**（无需迁移）。这一版修配置/输出与采集口径：

- `setup`：embedding key 按 `embed_key_env` 指定的变量名读取（`MNEMO_EMBED_KEY_ENV` 环境覆盖，与 `modelcfg.Get` 同源）；
  key 未设置告警只在 `cfg.Remote() && Configured()` 时报，带 `⚠` 前缀并入 warnings；`--json` 时输出纯 JSON（告警进 `warnings` 字段并去重）；
  探测尊重 `MNEMO_AUTODETECT`；`warnTee` 只收 ⚠ 整行 + `Flush` 补齐（续行并入只在 `embedNoteWarnings`）
- 采集/反馈：`--entrance all` 与非空分支同口径说明（`inject_skip` 排除）；索引循环跳过停用源（`SourcesAll` 带 `Enabled`）；
  `maintain` 停用源写 `capNote`；`--entrance` 帮助补注
- 诊断/脚本：三处脚本 SQLite URI 路径编码；`docs/命令参考.md` 注明 `all` 不含 `inject_skip`
- **地板**：本轮不改召回打分/注入渲染主链；发版后已用发布产物重钉（2026-12-26 05:04，`mnemo v0.5.17 / 4f29907`，
  快照 `bench-auto-20261226-044651-66952.db`，9 套 × 2 档 52 行），与 v0.5.16 表的 ±1 差异见 `docs/实测与基线.md` 的 12-26 段。
  **注意：`docs/实测与基线.md` 当前表已换成 2026-12-27 的重钉**（dev 构建 `8314266`、10 套 × 2 档，
  新增 `beam-long-30`，快照 `bench-auto-20261227-004739-54355.db`；生成时 P0–P7 未提交故印记为
  `v0.5.17-1-g4d7eba2-dirty`，源码即提交 `8314266`）——与 12-26 表的逐格差异与归因见该页 2026-12-27 段，
  不要把本条的 9 套/52 行当成现状表的口径。

## v0.5.16 · 2026-12-19

发布说明：`docs/releases/v0.5.16.md`。**schema 仍为 v24**（无需迁移）。这一版补齐注入判别片段/标题测量质量，
加一条 5 分钟「仅采集」快道，并把 MCP `memory_search` 取段默认从 2×600 B 调到 3×600 B。

- **判别片段与标题治理**：`InjectKeys` 过滤工具输出行/路径/代码载荷/“用 X 工具”操作自述（真人短句保留）；
  标题采集对机器首句（`}`/`git diff …`/`Task: …`）向后找首个自然语言 turn，全无回退旧行为；
  新增 `mnemo maintain --retitle-titles` 存量标题一次性回填与只读脚本 `scripts/retitle-probe.py`。
  活库回填实测：机器形状标题 739/1930（38.3%）→ 696（36.1%），改掉 43 条。
- **钩子「仅采集」快道**：新增 `mnemo maintain --capture-only`（只做登记源增量索引，不碰派生层）；
  `inject` / `mcp` 顺带触发两档：全量按 `MNEMO_MAINT_INTERVAL` 30m，未到期时按 `MNEMO_CAPTURE_INTERVAL`
  默认 5m spawn 仅采集；`MNEMO_MAINT=0` 同时关两档；全量完成也推进仅采集计时；维护输出/`--dry` 固定行
  `采集滞后：N 分钟`，`maint.Status` 并列展示快道状态（清洗控制字符/ANSI/Cf）。
- **MCP 取段预算**：`MNEMO_SNIPPET_EVENTS` 默认 2→3（`MNEMO_SNIPPET_BYTES` 600）；六格扫参中 3×600
  en-facts-v2 probe ② 33/60→40/60，recall p95 196 ms，实测 max 4092 B；`=0` 保留旧形状。
- **维护错误/边界**：`Due()`/`CaptureDue()` 查询错误显式上抛，时钟回拨视为到期；`--retitle-titles` 与
  `--capture-only` 同给报用法错，`--dry` 预演专用输出；回填失败仍尽力重建标题伪文档；
  `docs/环境变量.md`、`docs/命令参考.md` 同步。
- **地板**：同快照 A/B 下 `en-80 pro` 42/49/52 与三套可疑集 base/pro 网格逐格相同；`bench inject`
  `en-facts-v2` 44/58·25/58·1090 B、`inject-notes` 10/10·10/10·890 B 前后一致。
  发版后已用发布产物重钉（2026-12-19 17:38，`v0.5.16 / 5ae9558`，快照 `bench-auto-20261219-172331-81739.db`，
  9 套 × 2 档 52 行），与 v0.5.15 表的 ±1 差异见 `docs/实测与基线.md`。

## v0.5.15 · 2026-12-17

发布说明：`docs/releases/v0.5.15.md`。**schema 从 v23 升到 v24**（`query_log.skip_reason`，打开库时自动迁移）——
这一版把「per_turn 注入零命中 84%」这个被机器输入污染的读数治干净：加预过滤、补齐未索引样本的判定口径、
量化自动化会话的库增长贡献。命中判据 / 预算 / 渲染没改，九套八档基线不受影响（同日已在 v24 快照上重钉）。

- **探针输入预过滤（schema v24）**：harness 钩子（`--hook per_turn/session_start`）递进来的
  没有自然语言特征的输入 —— 纯括号行 `}`、`git diff <sha> -- <文件>`、子代理模板头 `Task: 审查范围是…`、
  `cmd/x.go: sym:123,` 这种路径引用、JSON/标签载荷、``` 围栏粘贴 —— **不再发召回查询**，只在
  `query_log` 留一行 `mode='inject_skip'` + `skip_reason`（不建 `inject_log` 行、不计入注入次数与零命中率）。
  被拦下时 `--json` 与正常路径**同一套 schema**（`empty/bytes/kept/latency_ms` 都在，多一个 `skipped` 原因码），
  探针侧 `jq .kept` 拿到 0 而不是 null。
  实测近 14 天零命中注入样本 332 条里 51.5% 是这类噪声，而它们把"per_turn 零命中 84%"这个数污染成
  不可用。关掉：`--no-probe-filter` 或 `MNEMO_INJECT_FILTER=0`；回放对账：`mnemo inject --filter-file <导出样本>`。
  命中判据/预算/渲染一行没动（bench 走另一条路，八套基线不受影响）。
- **`mnemo feedback adopt --reindex`**：先对已登记的采集源跑一次增量采集再重判，专治采纳漏斗第三级的
  「未索引」那一档（默认不开 = 纯统计零写）。本轮真库实测：未索引 61 → 61（**救回 0**）—— 那些 transcript
  已不在盘上，真因是采集时机而不是缺一个按钮（见 `docs/命令参考.md`）。
- **`mnemo feedback` 多一行预过滤账**：`探针预过滤 N 条（未发查询，不计入注入次数）：punct_only=… command_line=…`，
  配合 `query_log.skip_reason` 可逐条回放。

- **refs 镜像按剥到提交比 tag**：远端 tag 与本地 tag 可能是同一提交、不同形态（annotated tag
  对象 vs Gitee 自建轻量 tag，v0.5.13 实发就是），直接比对象 sha 会误报不一致，进删除分支
  后被「有 Release 拒删」拦下，整条镜像链停在 refs。现在两边都剥到提交比，提交一致的 tag
  不删也不重推（Gitee 不接受覆盖已存在 tag）。
- **refs 镜像 fetch 加 `--update-head-ok`**：`workflow_dispatch` 手工重跑时 checkout 的是 main
  而不是 detached HEAD，不带它 `git fetch` 会拒绝 `fetch into checked out branch`（exit 128）。

**地板**：发版后已用发布产物重钉（2026-12-17 20:52，`mnemo v0.5.15 / 95f3d00`，快照 `bench-auto-20261217-203757-27061.db`，
9 套 × 2 档 52 行）——与 12-17 02:33 那份（dirty 构建）逐格相同，详见 `docs/实测与基线.md`。

## 差账：别拿错数当基线

- **LoCoMo `@1 323→482` 是假的**。v0.4.4 记的那笔外部集收益来自**覆盖率跨查询串味 bug**
  （`r.evCovMax` 不逐查询清零）。修好的实现下，新旧判据都是 **323**；只有把 bug 放回去才得到 482。
  **基线是 323**（MRR 0.372 · R@8 0.551），`scripts/run-eval-ext.sh` 头部与本文件口径一致。
- 同一批里 LME raw `27→30` 同样被证伪（v0.5.0 已就地标注）。两笔都在 v0.5.0 的「把 v0.4.4 的
  两笔外部集收益证伪并写回去」里结清。

## 历史版本一览（v0.5.14 及更早）

| 版本 | 日期 | 一句话 |
|---|---|---|
| v0.5.14 | 2026-12-16 | 发布链修复（无 Go 代码改动）：CI 两个镜像 job 串行、`$name` 全角标点下 `set -u` 崩、`mirror-manifests.sh` 剥 `.git` 后缀、refs 镜像不再剪远端独有 tag；详见 `docs/releases/v0.5.14.md` |
| v0.5.13 | 2026-12-15 | 文档修正与发布链安全修复：README/英文页 MCP 绝对路径示例、`mirror-manifests.sh` 六处修（Gitee 令牌不串仓、镜像基址分离、authority 精确判据、去凭据 URL、临时仓清理、空仓库预检）、GitHub tap/bucket 补跑入口与四渠道矩阵；详见 `docs/releases/v0.5.13.md` |
| v0.5.12 | 2026-12-13 | 评测口径与排除表的安全护栏：`--exclude-since` 配 `--mode` 必须 `since-` 开头（破坏性）、体检/趋势/文档表只认默认 mode、`bench verify --append-excludes` 与 `--archive-excludes`、`SlimIndex()` 触发器自修；详见 `docs/releases/v0.5.12.md` |
| v0.5.11 | 2026-12-12 | `mnemoapi` 薄门面 + `SlimIndex()` 可选瘦身；`--exclude-since` 不污染地板、排除表与真值护栏、`doctor` 污染体检窗口修复、备份不互相覆盖 |
| v0.5.10 | 2026-12-11 | 站点与英文页体积跟到 17.8 / 19.2 MiB、体积门禁改成从 README 现读；`release.yml` 支持手工重跑（输入 tag）；清单镜像抽成 `scripts/mirror-manifests.sh`；CI 钉版本 shellcheck |
| v0.5.9 | 2026-12-10 | 排除表不再静默失效（绝对路径透传、真值拦截、一键归档僵尸）+ `--exclude-since` 对照口径 + 发布链三处真缺陷 |
| v0.5.8 | 2026-12-09 | 修「提示与门禁会说谎」：过期成绩按集种类重跑、doc 集不再按会话数判过期、Scoop 真装、Gitee 走 HTTPS 令牌 |
| v0.5.7 | 2026-12-09 | 文档层不再被 `.pi/`/`.backups/`/`site/` 抢答（升级需重建 doc 索引）；`doc-30` 入册；官网 + Pages；国内四渠道镜像 |
| v0.5.6 | 2026-12-09 | `doctor` 不再为已回滚的 Doc2Query 覆盖率报警；`install.sh` 装完不再假报「找不到安装位」 |
| v0.5.5 | 2026-12-09 | 二进制行为与 v0.5.4 一致，收口发布与分发链：Homebrew/Scoop 上线、`SHA256SUMS` 覆盖安装脚本、发布只走 CI 一条路 |
| v0.5.4 | 2026-12-09 | 先修测量仪器：成绩归因（schema v20，地板身份 = 版本 + commit）、家族通道默认开、wf 子会话入库、整库重钉 |
| v0.5.3 | 2026-12-06 | 文档版：README 只留定位与用法，数字与"不做"清单各回各的文档；无代码行为变化 |
| v0.5.2 | 2026-12-06 | 只改"能不能看见真相"：三个测量口径的真缺陷（两个会把结论带反）+ 转公开前必须清的隐患 |
| v0.5.1 | 2026-12-06 | 补丁：修一个并发下会崩进程的真缺陷（中间态挂在 `Recaller` 上），**请覆盖 v0.5.0** |
| v0.5.0 | 2026-12-06 | 两个静默改变排序的真缺陷（覆盖率/向量余弦串味）、评测一条命令化、**证伪 v0.4.4 的外部集收益**、公开预检固化成脚本 |
| v0.4.4 | 2026-12-05 | 召回可解释性与名次质量：命中带置信度、覆盖重排换判据（外部集收益后来查明是假象） |
| v0.4.3 | 2026-12-05 | B 线收尾：B5「部分证据准入」量成 tradeoff（默认关）+ 修钩子版本漂移 |
| v0.4.2 | 2026-12-05 | 补丁：`mnemo model off doc-vector` 从来没生效过（三道口子只查档位不读开关） |
| v0.4.1 | 2026-12-05 | 补丁：只修体检告警口径，真库上 `doctor` 从"2 个问题"变成 exit 0 |
| v0.4.0 | 2026-12-05 | 结论层第一次可核对（引文补全/核验/跨机搬运/冲突裁决/记忆层评测）+ orphan 降权 0.5 |
| v0.3.0 | 2026-12-01 | 召回四条通道转正（重排/页通道/覆盖率打分）+ 多证据评测 R@8，外加一条把基准报高的口径修正 |
| v0.2.1 | 2026-11-30 | 关系通道默认开（`MNEMO_NOTE_REL_W=0.9`）+ 体检误报修复 |
| v0.2.0 | 2026-11-30 | 笔记之间可以"声明关系"（带证据）；schema 从 14 段增量迁移收成单一基线 |
| v0.1.0 | 2026-11-29 | 首发：本地优先的 agent 记忆层，五平台静态二进制（均 ≤20 MB），`mnemo setup` 一条命令接入 |
