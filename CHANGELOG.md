# 变更记录

只记**用户看得见**的变化：新增能力、口径变化、破坏性改动。内部重构、调参过程、
被否决的实验不写在这里（它们在各文档与 `bench-tuning.md`）。

> **更早的逐条记录不在仓库里**：`v0.5.5` 及之前 15 版的全文（含每次实验、口径修正与负结果）
> 存在本机 `.backups/CHANGELOG-完整-20261209.md` —— 它从真实语料里量出来，带本机路径、会话标题与
> 题面片段，不随仓库发布。本文件只留最近三版的条目，更早的折成下文的「历史版本一览」。

## v0.5.20 · 2027-01-02

发布说明：`docs/releases/v0.5.20.md`。**schema 从 v26 升到 v27**（`query_log` 加 `near_miss`/`echo_blocked` + 新增 `note_usage` 表，打开旧库自动迁移）——
这一版把「注入之后到底有没有被用」做成影子数据先行，并修掉同步预演口径分叉与注入文本安全边界。

- **schema v27（影子先行）**：`query_log` 加 `near_miss`（被 minScore/预算裁剪的候选，只存 `[{sid,score}]`）
  与 `echo_blocked`（回声抑制挡下的条数）；新增 `note_usage` 表（per-note 近 30 天注入/采纳/最后采纳），
  由 `maintain` 按 1 天窗口粒度重算（空转不再全量重算，跨窗不失真）。
- **`feedback adopt` 回流视图**：顶部一行 30 天摘要；新增 usage 列 + zero-open 清单（30 天注入 ≥5 且采纳=0）；
  near-miss 直方图 + 自动调参建议行（分桶下界 0.016 避开随机串噪声带 0.013~0.016）；
  零注入时文本路径也照常输出 usage/zero-open 与 near-miss 两节（与 `--json` 同口径）。
- **注入侧**：回声抑制默认排除来源会话 = 当前 `--session` 的笔记（`MNEMO_ECHO=0` 关，只记计数）；
  有命中时在预算内追加尾提示 `深读: mnemo sessions ctx <Top-1 短id>`（超预算先截尾提示不截正文）；
  near-miss 的「是否已渲染」以**最终**注入文本为准（含判别锚/尾提示裁剪后），并处理短 id 前缀碰撞。
- **注入文本安全加固**：`shortSession` 除控制符外再剔除空格、`·`、全角冒号与双向控制符（U+202E 等；
  `note:` 伪 id 的 ASCII 冒号保留）；尾提示 sid 加字符白名单（字母数字 `. _ -`，≤64 字节）。
- **同步与体检**：`sync import --dry` 与真实导入共用缺省口径（空 `state` → `active`、空 `project` → `*`）；
  `ensureInjectLogSessionIndex` 补索引 Exec 失败不再缓存「已补」（下次调用重试），清掉一批存量低危债并补回归测试。
- **文档**：`docs/命令参考.md` / `docs/设计取舍.md` 补回声抑制、尾提示、near-miss 与 shadow 达标线口径；
  基线按 v0.5.20 发布产物重钉（10 套 × 2 档，schema v27）。

## v0.5.19 · 2027-01-01

发布说明：`docs/releases/v0.5.19.md`。**schema 从 v25 升到 v26**（`events_trgm` 谓词扩到 `kind IN ('tool_result','summary')`，打开旧库自动重灌）——
这一版把压缩摘要接进采集与召回、新增内置 `dsh` 采集源与 Claude Code 压缩后重注入，
补上跨机同步的删除传播（墓碑），并让坏文件/预索引信号不再静默。

- **压缩摘要入库与召回（schema v26）**：内置源把压缩摘要统一入库为 `kind=summary`（`role=system`，
  与同会话原文同 family，不 `++turn`）——Claude Code 认 `isCompactSummary: true` 的 user 行
  （`type:summary` 的 `/resume` 标题摘要仍零入库）、Codex 认 `{"type":"compacted","payload":{"message":…}}`、
  pi 的 compaction 行照旧。`events_trgm` 谓词扩为「≤500 字符 ∪ kind IN ('tool_result','summary')」，
  超 500 字摘要也能走子串路，存量库一次性重灌；超 `InlineMax`（2 KB）的摘要全文进 `event_blobs`。
  同族摘要折叠（摘要排前、其余同族命中折叠进 `family_summary_fold`，随 `MNEMO_FAMILY_EXPAND=0` 回退）。
- **新采集源 `dsh`（DeepSeek Harness）**：`~/.dsh/sessions/**/session*.zstd`，事件溯源 jsonl +
  zstd 流式解压（`compression: zstd`），采消息与 `compaction/summary` 摘要事件（`source.kind=plugin`
  的 runtime-context 快照不落库）；声明式源规格新增 `compression` / `require_cases` / `path_keys`；
  新增 `docs/适配矩阵.md`（各 harness 会话格式/压缩形态/可采集性/重注入通道）。
- **Claude Code 压缩后重注入**：`mnemo inject --hook session_start` 输出
  `hookSpecificOutput.additionalContext` JSON 信封，事件无 prompt 时取最后一条真实用户话当查询；
  `mnemo setup` 装双钩子（`UserPromptSubmit` 每轮 + `SessionStart` matcher=compact），
  命令路径含空格/引号自动单引号转义。
- **注入记账与实验开关**：带会话的注入在块末尾追加判别锚 `#m:<会话短id>:<seq>`（`InjectKeys`
  预留槽位），adopt 分母不再随渲染格式漂移；钩子模板升号 `mnemo-hook-version: 8`；
  新增 `MNEMO_INJECT_AUTO=1`（默认关）连续 `MNEMO_INJECT_AUTO_N`（默认 5）轮 0 采纳自动把预算
  1200 B 降到 600 B。
- **跨机删除传播（sync 墓碑）**：新增 `sync_tombstones` 表（project/kind/正文 hash + 删除时间，
  **不留正文**）；`note rm`/`forget` 硬删写墓碑，`sync export` 默认带 `tombstone` 类；
  `sync import` 不复活同认领键笔记、`--apply-tombstones` 才传播删除，非 dry 导入后自动重索引；
  笔记导入加内容 hash 第二判据；存量库一次性抹掉旧墓碑正文。
- **信号不再静默**：坏文件在 `index`/`maintain`/`setup`/`feedback adopt --reindex` 四个出口报计数与
  逐条路径（`--json` 进 `bad_files`/`preindex_errors`/`preindex_skipped`）；`maintain` 报摘要条数；
  `feedback gaps` 过滤 agent 固定报告模板句（`严格只输出…json`、四段收尾骨架）。
- **文档与工具**：`docs/环境变量.md` 补 `MNEMO_INJECT_AUTO`/`MNEMO_INJECT_AUTO_N` 与钩子升号约定；
  `docs/命令参考.md` 补 `dsh` 源；`scripts/precheck-public.py` 公开预检加固；
  基线按 v0.5.19 开发构建重钉（10 套 × 2 档，schema v26），体积承诺对齐 dist 实测（18.1 / 19.5 MiB）。

## v0.5.18 · 2026-12-31

发布说明：`docs/releases/v0.5.18.md`。**schema 从 v24 升到 v25**（`bench_results.embed_model` 归位正式迁移，打开库时自动补列）——
这一版补上失效结论归档（`mnemo archive`）、把会话向量压到 int8、修掉向量载入的静默截断与换模型不报警，
并收紧一批 CLI 参数/输出口径。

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

## 差账：别拿错数当基线

- **LoCoMo `@1 323→482` 是假的**。v0.4.4 记的那笔外部集收益来自**覆盖率跨查询串味 bug**
  （`r.evCovMax` 不逐查询清零）。修好的实现下，新旧判据都是 **323**；只有把 bug 放回去才得到 482。
  **基线是 323**（MRR 0.372 · R@8 0.551），`scripts/run-eval-ext.sh` 头部与本文件口径一致。
- 同一批里 LME raw `27→30` 同样被证伪（v0.5.0 已就地标注）。两笔都在 v0.5.0 的「把 v0.4.4 的
  两笔外部集收益证伪并写回去」里结清。

## 历史版本一览（v0.5.17 及更早）

| 版本 | 日期 | 一句话 |
|---|---|---|
| v0.5.17 | 2026-12-26 | setup/采集/诊断口径清理与脚本修；详见 `docs/releases/v0.5.17.md` |
| v0.5.16 | 2026-12-19 | 注入判别片段/标题测量质量 + 「仅采集」5 分钟快道 + MCP 取段默认 3×600 B；详见 `docs/releases/v0.5.16.md` |
| v0.5.15 | 2026-12-17 | 探针输入预过滤（schema v24，机器输入不再发召回查询）+ `feedback adopt --reindex` + 预过滤账行 + refs 镜像按剥到提交比 tag；详见 `docs/releases/v0.5.15.md` |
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
