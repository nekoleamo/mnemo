# 变更记录

只记**用户看得见**的变化：新增能力、口径变化、破坏性改动。内部重构、调参过程、
被否决的实验不写在这里（它们在各文档与 `bench-tuning.md`）。

> **更早的逐条记录不在仓库里**：`v0.5.5` 及之前 15 版的全文（含每次实验、口径修正与负结果）
> 存在本机 `.backups/CHANGELOG-完整-20261209.md` —— 它从真实语料里量出来，带本机路径、会话标题与
> 题面片段，不随仓库发布。本文件只留最近三版的条目，更早的折成下文的「历史版本一览」。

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

**地板**：这一版**未重钉**。库里现有地板行都带 `mnemo_version=v0.5.11`，而 `bench baseline`
按当前二进制取同版本行 —— 在 v0.5.12 下会报「没有当前版本的成绩」。要出新地板：
`mnemo bench auto --all --tiers base,pro` 再 `--promote`，随后 `--write-doc` 回写
`docs/实测与基线.md`（一次跑完 9 套 × 2 档，别手抄）。

## v0.5.11 · 2026-12-12

发布说明：`docs/releases/v0.5.11.md`。检索算法与库结构没动（schema 仍 v23）：给内嵌方开了
两道闸，并把一批「看着在、其实没生效」的口径问题清掉。

**用户可见**

- **`mnemoapi` 薄门面**：只开 12 包闭包，类型别名 + 一次性转发，不写业务逻辑；带模型的包不进
  内嵌闭包。同时暴露 `Bigrams` / `NoteBigram` —— 宿主写 `notes` 必须用**同一套切法**填
  `text_bigram`，形状对不上那条记录会永远搜不到且不报错。
- **`SlimIndex()` 可选瘦身**：`events_trgm` 实测占 234 MiB / 19.2%，只做"找会话"的内嵌方由
  中文 bigram + 英文词法就够。显式调用、**默认路径不动**；写 `meta.index_slim` 标记，版本跳变时
  不再把空表补回来，已瘦身再调直接短路；瘦身库的子串路由检索层自己关。
- **`--exclude-since` 不再污染地板**：`bench auto` 的冻结语料对照不再把成绩搬回活库
  （要搬得 `--promote`），实验快照也不会被后续评测静默清掉；`eval --save` 配它又不给 `--mode`
  直接拒绝，`sweep` 落库自动记 `mode=since-<日期>`。
- **排除表与真值的护栏**：真值读不到时打 ⚠ 明说「本轮无保护」；表读不到时
  `--append-excludes` / `--mark` / `calibrate --apply` 拒绝写回；归档前一条都匹配不到就拒绝
  （`--force` 才放行）、打印所用库路径、先写归档再改现役表。
- **`doctor` 的污染体检窗口修好**：只认 promote 搬进活库的地板行（以前取全表 `MAX`，
  `bench sweep --save && mnemo doctor` 会自己把窗口推到当下、体检空转），路径也做了归一。
- **备份不互相覆盖**：`.bak-日期-时分` 用 `O_EXCL` 占名，同一分钟内连跑两次加 `-2`；
  追加排除表前补行边界。

**发布链 / 仓库卫生（对使用者不可见）**

- `check-docs-consistency.py` 的检查项清单补齐第 9、10 项；`bench/golden/README.md` 不再钉死
  排除表条目数；测试不再覆写/删除真实的 `exclude-sessions.archive.txt`。

## v0.5.10 · 2026-12-11

发布说明：`docs/releases/v0.5.10.md`。站点与文档的数字对齐、发版链补上可重跑入口；
**召回行为与库结构不变**（schema 仍 v23）。

**用户可见**

- **站点与英文页的产物体积跟到 17.8 / 19.2 MiB**：数字条与 `site/en/index.html` 还写着 17.7，
  `docs/en/README.md` 那句也写着 17.7 / 19.1（它自己承诺「与中文页逐字同串」，被自己违反了）。
  门禁侧同时改掉「硬编码 17.7」：`check-site.py` 的体积格现在**从 README 现读**，
  `check-docs-consistency.py` 的 FACE 表补上 `docs/en/README.md` —— 下一版漏改会直接红。
- **`docs/实测与基线.md` 两处读数**：doc-30 pro 的 p50/p95 改成落库值 **65/86 ms**（原写 77/79 是
  v0.5.8 那批，属误标），并说明 `释义` 分类行 p95 318 ms 的来源；`0.955` 的括号改成宏观算式
  （`1−(3/8+1/6)/12`）—— 原来写的「54 条里最多覆盖 52 条」算不出来。
- **`docs/环境变量.md` 的 `MNEMO_LLM_CMD` 第二处口径**补上 `recall --deep` / MCP `deep:true`。
- **多轮审查遗留项清账**（TODO backlog 92 条核对，见 `.pi/wf`）：其中唯一真开着的就是上面那条文档口径。

**发布链 / 仓库卫生（对使用者不可见）**

- **`release.yml` 现在能手工重跑**：加 `workflow_dispatch`（输入 tag），各步统一读 `TAG = inputs.tag || ref_name`，
  checkout 也真的检出那个 tag —— 以前只能"再打一个 tag"或重跑整个 run（`gh run rerun --job` 在 run 未结束时被拒）。
- **清单镜像抽成 `scripts/mirror-manifests.sh`**：Gitee tap/bucket 的渲染 + 哈希对账 + 提交以前是内联 bash，
  job 挂掉后补不了；现在 `GITEE_TOKEN=… scripts/mirror-manifests.sh v0.5.9 --dry` 就能判断"要不要补"。
- **`publish.sh` 在 tag 前多两条硬拦**：发布说明标题里的「（未发布）」与 CHANGELOG 的「## 未发布」段
  会原样进 release 正文 / 让两个版本并列 —— 现在打 tag 前直接拒绝（判据只有一处：
  `check-docs-consistency.py --release-ready <tag>`）。**`mirror-repos` 自己下载 release 资产**
  （job 之间不共享工作区，以前它必然以「缺 SHA256SUMS」退出 1）。
- **CI 加 `shellcheck -S warning scripts/*.sh`**（版本钉 `v0.12.0`，与 `actionlint@v1.7.12` /
  `staticcheck@2026.2.2` 同一约定 —— 镜像自带的版本升级会在没人改代码时把 main 判红）：
  且**排在 actionlint 之前**（actionlint 会用 PATH 上的 shellcheck 判 run 块，装晚了等于没钉），
  下载包按两个架构的 sha256 字面量校验（shellcheck 的 release 没有 checksums 资产）。
  `bash -n` 只验语法，看不出 `set -euo pipefail`
  下 `cmd | grep -q` 的 SIGPIPE 竞态（SC2337，会让一条发布硬拦静默失效）与 `rm -rf "$x/$y"` 的
  空展开（SC2115）。三个既有告警一并修掉（`mirror-gitee.sh` 的 tag 保留判断、`package.sh` 的清理、
  `run-eval-ext.sh` 的死变量）。
- **清单渲染先出 GitHub 版再出 Gitee 版**：`--mirror gitee` 只写 `packaging-gitee/`，v0.5.9 那轮后面那条
  `diff` 对不存在的 `packaging/mnemo.rb` 报错，整步失败 → tap/bucket 停在上一版（已手工补齐）。

## v0.5.9 · 2026-12-10

这一版修的是「评测口径会静默失效」与「排除表没有维护机制」，顺带把 v0.5.8 发货时实测出的
三处发布链缺陷正式发出来（它们在 main 上修好过，但从未跑过真 tag）。**召回行为与库结构都没动**
（schema 仍 v23，`recall` / `inject` 的 SQL 与输出逐字不变）。

- **排除表不再静默失效**（评测口径，用户可见）：`bench` 家族的排除表默认值是**相对路径**，
  换个 cwd 就是 19 条排除全部静默生效不了，分数被"逐字抢答"压低却看不出原因。现在
  `bench auto` 把排除表解析成**绝对路径**（优先用 `eval-sets.txt` 所在目录）并沿 `sweep` → `eval`
  透传；显式给了路径却读不到时打一行 ⚠ 并标明"本轮不可归因"，**退出码仍是 0**
  （后台评测不能因为体检失败而整体失败）。`recall` / `inject` 不带该旗标时保持安静。
  `bench calibrate` 吃同一个坑（权重会建在污染分母上），一并告警。
- **`bench auto` / `bench sweep` 支持 `--exclude-since`**（评测口径，对照实验用）：把"语料冻结到
  某一时刻"的口径往下透传。**不落库**：落库行不新增 mode，也不动 schema —— 它只服务
  "冻结语料 vs 现行语料"的一次性对照。
- **排除表追加有了真值拦截**（`bench verify --append-excludes`）：以前只跳过**该条查询自己**的
  真值，A 题的脏候选完全可以是 B 题的真值 —— 2026-12-10 实测 4 条真值被追进排除表，
  multi-pages 整套 R@8 上限被锁在 0.955。现在按 `--expect-dir` 读全部在册集，命中任何一套真值的
  候选一律不追加，并打出一共拦了几条；备份从滚动覆写的单个 `.bak` 改成 `.bak-YYYYmmdd-HHMM`。
- **`mnemo doctor` 新增两条排除表体检**（都是**只报不写**）：
  ① 「含题面但未排除」—— 时间窗 = 最近一次带版本印记的地板行之后的新会话（实测 7 个会话 /
  0.53 MB），判据沿用 `bench contaminate`（同一会话逐字含 ≥2 条题面），实现改成"一次取窗口正文 +
  内存比对"（实测 77 ms 级，不把 2.4 s 的体检拖成 3.7 s），库无地板行 / 窗口过大都显式说明；
  ② 「僵尸排除条目」—— 按前缀在当前库**查无此会话**的条目，三态分开报（活 / 软删 / 查无此会话），
  **软删一律只报不搬**（行还在、源文件可能被游标重写回）。
- **排除表归档**（`bench verify --archive-excludes`，默认 dry-run，加 `--apply` 才写）：只搬
  "查无此会话"的僵尸条目进 `exclude-sessions.archive.txt`，归档行自带
  `<id>  # 归档日期 · 原注=… · 当期条目数=N`（表不入库，这是唯一能追到当时口径的线索）。
  写前备份带时分；**硬前置**是归档文件已被 `.gitignore` 覆盖，未覆盖直接拒绝运行。
- **仓库卫生 / 防泄露**：`.gitignore` 原来只忽略精确名 `bench/golden/exclude-sessions.txt`，
  `git check-ignore bench/golden/exclude-sessions.archive.txt` 实测返回 1 —— 归档文件一建就会被
  git 跟踪，把真实会话 id 提交进公开仓（2026-11-28 清洗移出的正是它）。规则已扩成
  `bench/golden/exclude-sessions*.txt*`，并把 `git ls-files bench/golden/` 断言接进
  `scripts/check-docs-consistency.py`（第 9 项）。现役表同时按年份加注释分节（解析器只跳 `#` 行）。
- **评测口径的一次对照实验（未合入）**：把「排除在融合之后才剔」改成在通道层剔的两个变体
  （A = 剔除提前、深度仍 200；B = 只把候选深度提到 200+len(Exclude)）在 8 套会话集 × 2 档上各跑一遍
  （全程 `--save` 关着）：B 的 16/16 格与基线逐格相同，A 有 10/16 格变动且 paraphrase-60 / notes-20
  两档都掉 @1 → 按「任何一套掉分即回滚」处理，**本轮不进版本**。这是评测口径的实验记录，
  线上 `recall` / `inject` 的 SQL 与行为逐字不变；数据与判据见 `docs/方法-评测与调参.md`。
- **发布链三处真缺陷**（用户可见的部分只有一个：官网版本号）：

- **Gitee 附件镜像实际上传不上去**：新建 Release 时那句提示写进了 stdout，被
  `id="$(release_id)"` 一并捕获 → 后续请求的 URL 里掺了整句中文，curl 报
  `Malformed input to a URL function`；而前几步都是 `|| true`，于是日志看上去像
  "清理旧版本成功、上传全失败"。现在提示走 stderr，id 只认纯数字。
- **主仓 refs 镜像会删掉 Gitee 的 main**：tag 触发的 checkout 是 detached HEAD，本地没有
  `refs/heads/main`，`--prune` 把远端 main 当成"本地已删"，Gitee 直接拒（`refusing to delete
  the current branch`）。现在 push 前先把远端 heads 抓成本地同名 ref。
- **`release: published` 触发不了 Pages**：用 `GITHUB_TOKEN` 建的 release 不会再派发新的
  workflow run（防递归），站点版本号会一直停在上一个 tag —— v0.5.7 里那条"发版重建"其实是假修。
  现在 release job 末尾显式 `gh workflow run pages.yml`（补 `actions: write`），
  pages.yml 也补上 `workflow_dispatch`。

## 差账：别拿错数当基线

- **LoCoMo `@1 323→482` 是假的**。v0.4.4 记的那笔外部集收益来自**覆盖率跨查询串味 bug**
  （`r.evCovMax` 不逐查询清零）。修好的实现下，新旧判据都是 **323**；只有把 bug 放回去才得到 482。
  **基线是 323**（MRR 0.372 · R@8 0.551），`scripts/run-eval-ext.sh` 头部与本文件口径一致。
- 同一批里 LME raw `27→30` 同样被证伪（v0.5.0 已就地标注）。两笔都在 v0.5.0 的「把 v0.4.4 的
  两笔外部集收益证伪并写回去」里结清。

## 历史版本一览（v0.5.8 及更早）

| 版本 | 日期 | 一句话 |
|---|---|---|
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