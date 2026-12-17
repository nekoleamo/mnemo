# 变更记录

只记**用户看得见**的变化：新增能力、口径变化、破坏性改动。内部重构、调参过程、
被否决的实验不写在这里（它们在各文档与 `bench-tuning.md`）。

> **更早的逐条记录不在仓库里**：`v0.5.5` 及之前 15 版的全文（含每次实验、口径修正与负结果）
> 存在本机 `.backups/CHANGELOG-完整-20261209.md` —— 它从真实语料里量出来，带本机路径、会话标题与
> 题面片段，不随仓库发布。本文件只留最近三版的条目，更早的折成下文的「历史版本一览」。

## 未发布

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

## v0.5.14 · 2026-12-16

发布说明：`docs/releases/v0.5.14.md`。这一版**没有 Go 代码改动**（检索算法、库结构、产物形态与
v0.5.13 逐字相同，schema 仍 v23）：只把发布链的一批真缺陷放出来 —— 上一版实发时国内镜像
建出的 tag 落在旧提交上、Gitee 令牌两次以不该有的形态出现在 URL/argv 里、refs 镜像会把
远端独有 tag（连同它的 Release 与附件）静默删掉。

**发布链（维护者用，2026-12-15 补跑 v0.5.13 的四渠道时现场踩出来的）**

- **CI 里两个镜像 job 不再抢跑**：`mirror-gitee` 现在依赖 `mirror-repos` —— 以前两个都只
  `needs: release`，于是并行：附件 job 建 Gitee Release 时，Gitee 会把 tag 造在它当时的默认
  分支头上，1 秒后 refs 镜像推同名 tag 被 `reference already exists` 拒掉（Gitee 不接受 force
  覆盖已存在的 tag）→ 清单步不跑，而国内用户按 tag 取到的是上一版代码（v0.5.13 实发就是这样）。
  refs 步还加了一道守卫：本地有同名 tag 而对象不同时先删再推（远端独有的 tag 不碰）。
- **`$name` 紧跟全角标点在 `set -u` 下会直接挂掉**：UTF-8 locale 里 bash 允许多字节字节进标识符，
  `echo "…：$shown_url（GitHub 侧…"` 不是打印文案而是 `dst▯: unbound variable` —— 错误分支自己先炸，
  把要给人看的那句话吞掉。四例已改花括号（`mirror-manifests.sh` 的无写权限与 --dry 分支、
  `gen-packaging.sh` 的 `--mirror` 报错、`mirror-gitee.sh` 的清理日志），并在 ci.yml 里按形状
  扫一遗（shellcheck 与 `bash -n` 看不出来）。
- **`mirror-manifests.sh` 不带 `--dir` 时拿不到 release**：从 `origin` 推导仓坐标的正则里
  `\.git` 会被贪婪捕获组吃掉（`[^/]+` 能吃 `mnemo.git`），于是本地跑的是
  `gh release download <tag> --repo owner/name.git` → `release not found`（CI 有 `GITHUB_REPOSITORY`
  所以看不出来）。现在显式剥后缀。
- **refs 镜像不再剪远端独有的 tag**（真 git 2.54 本地裸仓实测）：上面那句「远端独有的 tag 不碰」
  在一条 push 同时带 heads+tags 两个 refspec 加 `--prune` 时并不成立 —— `--prune` 按 refspec 的
  **目标**匹配，于是远端独有的 tag 被静默 `[deleted]`；在 Gitee 上这等于连带删掉它的 Release
  与全部附件，而且整条路径绕过「API 确认没挂 Release 才允许删」的守卫。现在分两条 push，`--prune`
  只跟 heads（分支照旧对齐）。代价：Gitee 上退休的 tag 不再自动清理，要删得手工
  `git push <gitee-remote> :refs/tags/<t>`。顺手补两个口径：① 鉴权失败也可能被伪装成「没有
  Release」，所以首次要删之前先 GET `/user` 确认令牌可用（常规路径不产生额外调用）；② 真令牌
  实测 Gitee 对没有 Release 的 tag 返回的是 **200 + body `null`**（不是 404），判据改成「200 且
  `null` 或 404」才视为无 Release，其余（401/5xx/000/200 带对象）一律拒删。
- **Gitee API 令牌不再进 URL query**：`release.yml` 的 refs 步与 `mirror-gitee.sh` 改用
  `Authorization: Bearer`（真令牌实测 200/401），令牌经 curl `--config -` 从 stdin 下发（既不落
  服务端/代理访问日志，也不进 `ps` 可见的 argv）；`mirror-manifests.sh` 的 Basic 串改成
  `gitee_git` 内 `local` 现算，不再常驻 shell 变量。
- **发版镜像的 Gitee 令牌不再进 URL、也不再进 argv**：`release.yml` 的 refs 步与
  `mirror-manifests.sh` 改经 `GIT_CONFIG_COUNT/KEY_0/VALUE_0` 下发 `Authorization: Basic`
  （`git -c` 会把含令牌的 key=value 曝在进程命令行里）；缺令牌的报错文案改成如实说
  「三仓代码/清单镜像与附件镜像均未跑」（mirror-gitee 已依赖 mirror-repos）。
- **`mirror-gitee.sh` 令牌与外部输入的加固**：令牌格式守卫改成白名单（只认 `[0-9A-Za-z]`，
  tab 等其余元字符一并拒）并下沉到 `api_curl` 这个唯一出口（此前只在 `need_token`，新增带令牌的
  调用路径会静默漏防）；`prune_foreign` 拿到非数字 release id 时从「告警后跳过」改为 fail-closed
  退出；`safe_echo` 剔除控制字符、截断并中和 `::`（Actions runner 会解析 `::word::` 工作流命令），
  所有外部返回的 id / tag / 附件名在告警与日志里回显都走它。

**地板**：发版当日已重钉（2026-12-16 02:16，`v0.5.14 / a78662b`，快照
`bench-auto-20261216-020208-68608.db`，9 套 × 2 档 52 行）。Go 代码与 v0.5.13 逐字相同，
差异全归语料增长：`en-80` base `@1` 39→38、`en-holdout` base `@8` 41→43 / pro `@8` 48→49、
`needles-950` 两档 `@3/@8` 635/637→639/641、`multi-pages` 两档 `R@8` 各 +0.01、
`paraphrase-60` base `@8` 14→15；其余逐位不动。详见 `docs/实测与基线.md`。
## v0.5.13 · 2026-12-15

发布说明：`docs/releases/v0.5.13.md`。**召回代码、库结构与产物形态和 v0.5.12 逐字相同**
（无 Go 代码改动，schema 仍 v23）—— 这一版发的是文档修正与发布链安全修复。

**用户可见**

- **README / 英文页的 MCP 配置示例改成展开后的绝对路径**：`setup` 写进 harness 配置的本来就是
  展开后的绝对路径，而 harness 起 MCP 进程不经过 shell —— 照抄旧示例里的 `~/.local/bin/mnemo`
  会把 `~` 当成目录名，报找不到可执行文件。中英文两版同步，并各补一句原因。

**发布链 / 仓库卫生（对使用者不可见）**

- **`scripts/mirror-manifests.sh` 六处修改**（上一轮审查的 finding 全在这个脚本）：
  Gitee 令牌不再拼进 GitHub 的 clone/push URL（A 家令牌发给 B 家；且 URL 内嵌凭据被拒后 git 不再
  咨询 credential helper，`--github` 在 clone 步必败）；单一 `MIRROR_BASE` 拆成 `GITEE_MIRROR_BASE` /
  `GH_MIRROR_BASE`（以前 `--github` 会静默推到 Gitee 基址、还打印「已更新」）；令牌判据从「含 gitee
  子串」改成 authority 精确等于 `gitee.com`（`https://gitee.example.com` 不再拿到令牌）；写权限失败
  的提示改打**不含凭据**的 URL（本地跑会把令牌留在终端与日志里）；含令牌的临时仓清理统一到一个
  EXIT trap（以前第二个 trap 会顶掉第一个，默认路径下临时仓不清）；空仓库跳过 `push --dry-run`
  预检，首个清单提交不再被「源引用不存在」挡在门外。
- **GitHub 侧 tap/bucket 有了补跑入口**：CI 只镜像 Gitee 那两份，GitHub 的两份现在用
  `scripts/mirror-manifests.sh <tag> --github` 补（同一套渲染、读 release 资产的 `SHA256SUMS`）；
  `docs/发版检查.md` 第 2 步随之改成四渠道矩阵 —— 发版清单要求六渠道同版本。
- **`precheck-public.py` 的 3b 归零**：`GH_USER` 默认值那行把裸用户名写进了代码，公开门禁恒红 →
  发版前置门永远过不了；按门禁自己的形状白名单改成带公开仓坐标的写法（事实不藏，痕迹去掉）。
- **README 压到 84 行**（验收线 ≤85）：`三个数字` 段与上面的红线表逐字重复的体积/延迟读数压成单行，
  细节推给 `docs/实测与基线.md`；不动任何事实。
- `.gitignore` 忽略 `.codegraph/`（10 MB 级本地图谱索引，不该随库分发）。

**地板**：发版当日已重钉（2026-12-15 07:26，`v0.5.13 / b4f9165`，1690 会话，52 行）—— 本版无召回代码改动，
差异全归语料（会话 1448 → 1690、文档 546 → 548 文件）：`needles-950` 两档 `625/639/641 → 619/635/637`、
`multi-pages` 与 `xling-69` 两档 `@1` 各 −2、`paraphrase-60` pro `21/24/26 → 20/23/25`，`en-80` / `notes-20` 不动。
详见 `docs/实测与基线.md` 的同日段落。

## v0.5.12 · 2026-12-13

发布说明：`docs/releases/v0.5.12.md`。检索算法与库结构没动（schema 仍 v23）——
这一版是评测口径与排除表的安全护栏，其中一条是**破坏性**的。

**用户可见**

- **`bench eval --save` 配 `--exclude-since` 时 `--mode` 必须以 `since-` 开头**（破坏性）：
  以前只挡 `mode=''`，非空同名组（例如 `--mode fix`）仍会被先删后插、把真实成绩顶掉。
  `bench sweep` 自动生成的组名从 `since-<日期>` 改成 `since-<日期-时分>`，同一天两次不同
  时间窗的对照不再互相覆盖。
- **体检 / 趋势 / 文档表只认默认 mode**：`doctor`、`/trend`、`--write-doc` 不再把实验口径
  （`mode=since-…`、`--mode fix --save`）当成现值。若你以前用 `--promote` 把 since 行搬进
  活库，它们会从“当前成绩”里消失（数据仍在，`bench baseline` 里按 mode 单列）。
- **新增 `bench verify --append-excludes --allow-no-truth`**：真值前缀读到 0 个时默认拒绝
  写盘（零保护下追加的候选可能含其它题的真值，等于删掉它们的上限），要写必须显式承认代价。
- **`bench verify --archive-excludes`**：排除表为空 / 只剩注释时不再误报「指错库」而拒绝；
  归档表重写改成「先备份 → tmp+fsync+rename」，同一批 id 不重复写，且只把**实际写入**归档的
  条目从现役表搬走（以前两边集合可以不一致）。
- **内嵌方（`mnemoapi`）**：`SlimIndex()` 的短路判据现在包含三条触发器形态 —— 瘦身库丢了
  触发器会自己修回来；注释里补了完整回滚步骤（删 `meta.index_slim` → 删瘦身触发器 →
  `mnemo db repair` → `INSERT INTO events_trgm(events_trgm) VALUES('rebuild')`）。
- **`doctor` 的排除表体检**：地板行身份改用 `sameFile`（软链 / 相对路径不再漏判），扫表出错
  不再当成「没有地板行」。

**地板**：发版当日已重钉（2026-12-13 09:10，`v0.5.12 / 4621be9`，1448 语料，52 行）——
与 v0.5.11 相比只有 `paraphrase-60` pro `@8` 27 → 26（一条，噪声带内），详见
`docs/实测与基线.md` 的同日段落。重钉命令：`mnemo bench auto --all --tiers base,pro`
再 `--promote`，随后 `--write-doc`（一次跑完 9 套 × 2 档，别手抄）。

## 差账：别拿错数当基线

- **LoCoMo `@1 323→482` 是假的**。v0.4.4 记的那笔外部集收益来自**覆盖率跨查询串味 bug**
  （`r.evCovMax` 不逐查询清零）。修好的实现下，新旧判据都是 **323**；只有把 bug 放回去才得到 482。
  **基线是 323**（MRR 0.372 · R@8 0.551），`scripts/run-eval-ext.sh` 头部与本文件口径一致。
- 同一批里 LME raw `27→30` 同样被证伪（v0.5.0 已就地标注）。两笔都在 v0.5.0 的「把 v0.4.4 的
  两笔外部集收益证伪并写回去」里结清。

## 历史版本一览（v0.5.11 及更早）

| 版本 | 日期 | 一句话 |
|---|---|---|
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
