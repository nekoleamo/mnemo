# 变更记录

只记**用户看得见**的变化：新增能力、口径变化、破坏性改动。内部重构、调参过程、
被否决的实验不写在这里（它们在各文档与 `bench-tuning.md`）。

## 未发布

### 用户看得见的变化
- **`mnemo model ls --format md` 末段多了「已退役的通道」表**：负结果是这个项目最贵的资产，
  以前只写在文档里、v11 之后再没人核对过；现在搬进 `tier.RetiredCap` 生成，
  文档与此比对（`TestDocRetiredTableUpToDate`），并有一条用例保证退役通道不会悄悄回到能力表。
- **`mnemo note review --accepted --older-than 90d`：抽样复核"这个决定还成立吗"**（2026-12-04）。
  按"最久没动过"排序，每条带三个信号（多久没动 / 来源会话还在吗 / 引文核过没有），
  y=仍成立（不改库）、n=作废、s 跳过、q 退出；`--dry` 只列候选。默认行为（过 pending）不变。
- **`--since 7d` 这类写法现在真的认了**：帮助里从很早以前就写着支持 `7d / 24h`，实现只认绝对时间戳 ——
  sync / recall / sessions / bench / note propose / note review 六个命令统一修好。
- **跨机同步现在连"结论之间的关系"一起搬**（schema v19）。以前 `sync` 只搬笔记正文与状态：
  一台机器上 `supersede` 了一条旧结论，另一台仍把它当有效结论召回，两边各自维护一套取代链 ——
  记忆分裂比单条错更糟。现在 `sync export/import` 会带 `declared` 边（人看过证据写下的），
  按 `(project, kind, 正文)` 认领，导入摘要里多一行"声明边：新增/已存在/两端没都在本机"。
  同时新列 `notes.source_foreign` 把"来源在别的机器"（正常）与"来源被忘了"（该淘汰）分开 ——
  `note verify` 不再把对端同步来的结论报成 orphan。
- **`MNEMO_NOTE_ORPHAN_W`：来源会话已不在的结论可以降权/丢弃**（默认 1 = 不变）。
  实测（925 MB 快照）：设 0 时 8 套召回集一字不变（notes-20 9/10/10、paraphrase-60 5/12/16、
  needles-950 629/634/636），而 3 条 orphan 结论从"全被排到第 1 名"变成"不再被召回"。
  默认没开的原因写在 `docs/设计取舍.md` §1.3：跨机同步来的笔记在本机也长这样
  （`source_session` 指向对面那台机器），默认开等于把对端记忆静默降权。
- **`mnemo model ls --format md --from-bench`：能力表的"实测"列可以用本机真实成绩**（2026-12-04）。
  档案里的 `Evidence` 是当时那次实验的快照，本机重跑过之后两边会对不上；这个开关把列换成
  `bench_results` 里对应集名的最新一次（两档都取最新、分母跟着换）。文档那张表仍由 Evidence
  生成（可复现），本机视角与档案视角分开。
- **`mnemo status` 现在会报"能力总开关"**：`MNEMO_CAP_<KEY>=0` 关掉的能力直接显示在状态页，
  不用再猜"为什么这条通道不出现"。
- **新增 `mnemo bench memory --set <题集.jsonl>`：记忆层第一次可量化**（2026-12-04）。
  三类题：`hit`（正确结论该被召回）、`miss`（**已作废的结论不许再被召回**）、
  `issue`（`note verify` 该把它挑出来）。指标：hit@1/@k、歧视力（分母是 miss 题数）、检出率、
  孤儿率。以前所有关于"错误记忆"的调优（stale 降权、注入加日期、引文门槛）都只能靠感觉。
- **新增 `mnemo note conflicts`：判出来的"结论相反"终于有人看见**（2026-12-04）。
  `note links --judge` 是模型离线判的，judged 边默认不进注入（怕误判），于是判完就没人管，
  两条相反的结论继续同时参与召回。现在一条命令列出待裁决的对：两边正文、谁更新、谁核验过，
  并按更新时间给出 `supersede` 的正确方向（写反会取代错的那条）。裁决完自动消失。
- **`mnemo note ls --at 2026-11`：看那时**当时生效**的结论**。facts 早有双时间轴
  （`fact ls --at`），笔记层只有"—"；现在按 `created_at` + 取代者的更新时间推。
  回答"当初我们是怎么定的"不用再去翻会话日志。
- **笔记带"来源引文"，accept 时核验**（schema v18，`notes.quote` / `notes.verified_at`）。
  `note propose` 抽候选时顺手存下原话；`note accept` 把引文与来源会话的事件**逐字比对** ——
  对不上就拒绝接受（`--force` 才能接受，且记成未核验、在 `mnemo note verify` 里列为 `quote-mismatch`）。
  这是"把来源里的意思抽歪了"这类错误唯一的自动发现手段：那种错句子通顺、来源也确实在，
  只有比对原话才看得出来。界面（笔记页的接受按钮）不给 `--force` —— 顺手点一下不该关掉这道闸。
  老笔记升级后一律"未核验"（这是事实不是缺陷）。
- **`note verify` 不再把"短会话 id"报成 orphan**：`--session 01a000f` 这种八位前缀写法在库里
  有一批，核验按前缀补齐（唯一命中才算），写路径（`note add --session`）也顺手归一成完整 id。
  这条修的是新功能自己第一次真跑的假告警 —— 10 条 orphan 全是真的存在、只是 id 写法不同。
- **新增 `mnemo note verify`：找出已经对不上现实的结论**（2026-12-04）。写路径一直很保守，
  但"结论过期之后谁来发现"是空的 —— 错的结论一直以真值形态参与召回。只报两类机械可判的：
  来源会话没了（`orphan`）、结论里的路径在项目/文档层索引里都没了（`stale-path`）、
  引文对不上（`quote-mismatch`）；`--json` 给 GUI，退出码非零给脚本。
  `--unverified` 另列"没核验过"的（提示级、不影响退出码），`--recheck` 把引文逐字命中的标成已核验。
  真库首跑 15 条（10 orphan + 5 stale-path），`doctor` 里也会提示"结论层有 N 条对不上现实"。
- **新增 `mnemo note supersede <新> <旧> --evidence …`**：换结论一次做完三件事 ——
  写 `supersedes` 边（证据必填）、旧结论退出召回但留档、把相关页标 stale（不自动重建）。
  以前要记 `note add --rel supersedes:N` / `note accept --rel …` 两种写法，而"旧结论会退出召回"
  这件事藏在 `--rel` 的副作用里。
- **一条能力一个总开关：`MNEMO_CAP_<KEY>=0`**（2026-12-04）。以前做消融要手拼十几个通道旋钮
  （README 里那些表就是这么来的，读者无法复现）；现在一行关一条，`mnemo model ls` 会显示
  `← 被 MNEMO_CAP_… 关掉`。零模型能力在启动时把它的旋钮置 0（打一行提示，**子进程继承**），
  pro 能力由闸门直接拒绝；`1` 不强制开（"需要模型的能力一律 opt-in" 这条纪律不被环境变量绕过）。
  哪些旋钮归哪条能力、哪些旋钮没有开关（融合常数、全局先验、没有独立 key 的通道），
  现在都在 `internal/tier` 里登记，并由 `TestCapabilityEnvCoversRegistry` 对照注册表校验。
- **`mnemo model off` 真的关得掉 page-llm / rel-extract / note-contradict**（2026-12-04）。
  这三个入口以前只查档位不查开关，`model off` 敲完照跑而 `model ls` 显示「关」—— 死键，
  比没有开关更坏。现在它们和 card-refine / fact-extract / digest 一样过 `requireCap`（档位 + 开关）。
- **`mnemo model ls` 与 `model on` 不再互相矛盾**：配置信息（用哪些配置项 / 开关是哪个 / 怎么探活）
  从三份硬编码合成 `internal/modelcfg` 的一张 `specs` 表。以前 `ls` 说 digest「没有开关与配置」，
  同一进程里 `model on digest` 却提示缺 4 项配置；现在两边同一份真相。
  同时 `model test rerank-local` 有了探活（查 `/health`），`model ls` 也不再谎报 `rerank-local` 为「关」
  （它的开关是 `MNEMO_RERANK_URL` 地址非空，以前不认这个）。
- **`mnemo model ls --format md`**：输出能力表 markdown。`docs/架构-档位边界.md` 里那块现在是它的
  生成结果，并有测试比对（手抄的那份已经错账：少 9 条、多 3 条早已删掉的通道）。
- **`mnemo doctor` 的档位提示现在认 `MNEMO_TIER`**：以前体检看的是库里的 `meta.tier`，
  所以 `MNEMO_TIER=base mnemo doctor` 仍会按 pro 报“embedding 没配”；现在重排/embedding
  两项跟实际要跑的档位一致（与召回主链路同一条闸）。
- **新增 `mnemo bench reflect`：答案层的判据**（§146）。跑 `reflect` 并检查"当初为什么这么定"
  的证据包里有没有那条记录 —— 真值是**引用串**（`note:12`/`fact:273`/`page:1`），`expect` 是或关系
  （同一条决策常既有笔记也有事实）。指标与 `bench eval`/`doc` 同一套：证据@1/@3/@8、MRR、
  **平均证据数**（防乱塞）、p50/p95。套集格式见 `bench/golden/README.md`。
  它可证伪：`MNEMO_REFLECT_RELAX=0`（退回老语言闸）时 12/12 → **10/12**、MRR 1.00 → 0.83。
- **`mnemo reflect` 的证据包修好了：`为什么 X` 能看到笔记，「最贴题的那条」排第一**（§145）。
  两个根因都修了：① 语言闸只数汉字，`为什么 legacyctx 退役`（5 汉字 + 1 英文词）被判“不像人话”，
  **整条笔记路被挡**（同题：闸关时 0 条笔记命中，`MNEMO_NOTE_GATE=0` 时 4 条）；
  现在多认「≥2 汉字 + 1 个像词的英文 token」，随机串（`zzq4d65822107fcfd52…`）仍被挡。
  这条放宽**只对 `reflect` 开** —— 全局开会让 multi-pages hit@1 掉 1（笔记抢了会话真值的位置）。
  ② 结论层原本按时间正序，最贴题的常排第 3、4；现在按**与问题的覆盖率**排序，
  零共同词的条目直接丢。判据（自建 10 条“为什么这么定”题）：证据 hit@1 **8→10**、MRR **0.87→1.00**。
  顺带修掉重排后同一份输出里出现两次「## 结论」小标题的渲染缺陷。

- **`mnemo note propose` 抽得更准、铺得更广，而且**不再自动转正**（笔记层从 29 → 208 个会话有结论）。
  三处改动（实测见 `bench-tuning.md` §144）：
  · **扫描改成会话分片**：以前是"全局取最近 4000 条事件"，而一条长会话就上千条、把窗口吃满，
    于是 accepted 笔记只覆盖 **29/604 个会话（5%）**；现在先挑会话（优先还没有结论的）、再在
    会话内取最后 80 条事件，全库 604 个会话跑一遍 **2.7 s**。
  · **六条自包含性判据**：句首指代（`Profile.Pronouns` 里早定义、一直没用）、`**` 强调残留、
    报告行（`文档：A / B / C`）、命令句（`顺带把…改成…`）、列表小标题（`A.` / `二、`）、
    空壳评价（`修好了，而且确认了…`）全部当噪声挡掉。
  · **机器抽的永远半票**：分数再高也不自动 `accepted`。实测（同一冻结快照 A/B）自动 accepted
    会让 `notes-20` hit@1 **10 → 9**（一条与真值同义的机器笔记把真值挤到第 2），改成
    `provisional`（半权重）后回到 10/10。`--accept` 才是"我信这批、全转正"。
  新旋钮：`--sessions`（0 = 全库，默认）、`--events-per-session`（80）、`--min-score`（按精度档量 A/B）。
- **`mnemo sync` 补上事实层 + 合并规则变严（跨端“结论层”真正可用）**。以前只搬笔记/页/合成问，
  且导入只是“按正文去重、只增不删”；现在：
  · **facts 一起搬**（镀 991 条 / 417 个会话），因为“这个决定后来被什么推翻”只在 facts 里；
  · 来源会话不在本机的，`session_id` **置空而不是丢弃**（跨会话 id 不会重合）；
  · **不复活**：本机已 superseded/invalid 的结论，对端还当 active 时不会被导回来（计“不复活”，等人裁决）；
    反向（本机 active、对端已否定）则采纳——这才是同步该干的事。
  · 笔记合并改成按 (project, kind, 正文) 认领 + `updated_at` LWW，**本机 `pinned` 的一律拒改**。
  · `sync export/import` 接受**位置参数**（`mnemo sync export /tmp/x.jsonl`，文档一直这么写，
    而它以前只认 `-o`、位置参数被静默忽略 ⇒ 用户以为落盘了，其实写进了 stdout）。
  · 页的合并改成比 `updated_at`：`revision` 是本机自增编号，跨机比它永远对不上，
    实测会让每轮同步把 20 页重复“更新”一遍（非幂等，还会往 page_revisions 里灌垃圾）。
  · 不搬 **cards**：`cards.session_id` 是外键指向本机会话，跨机搬过去直接违约。
- **`bench eval/inject` 默认拒绝在活库上量（`--allow-live` 才放行）**。活库的后台维护会重建页/卡、
  当前会话还在往里涨，量出来的数"过一周就不是一批"。判据只看有没有人在写这个库：
  `<库>.maint.lock` 存在 / `<库>-wal` 非空 / 与默认库是同一个文件（软链目标也算）。
  落在**临时目录**里的库按快照对待不拦（`MNEMO_DB=/tmp/snap.db` 这类配方照常用）。
- **`mnemo db backup` 给快照写一张 `.snapshot` 名片**（冻结时刻 + 源库 + schema）：
  留存的快照复量时守卫认得它，会打印"快照：12-01 22:21 冻结自 …"而不是当成活库拦下。
- **`bench verify --append-excludes`：排除表一条命令补**。报"真值不唯一/永久污染"时，它会列出
  **多出来的会话**（扣掉真值自己，按开始时间新→旧，最新那个通常就是刚写文档的会话），
  一条命令写进 `bench/golden/exclude-sessions.txt`（先备份 `.bak`、只追加新的、写 8 位短 id 与出处）。
  以前这一步是"看数字不对 → 翻库找 id → 手编辑"的人工往返。
- **`bench inject` 改成进程内跑注入主链**（此前每条查询 `rootCmd()` 跑一遍 `inject`）。
  那条路会 opportunistic spawn `maintain --force`，几十条查询并发就把 embedding 服务打满、
  向量路 300 ms 超时静默降级（实测会话命中 45/58 → 1/58，看着像代码回归）。现在直接调
  `runInjectQuery`：输出与 CLI **逐字节一致**、没有子进程、也**不再需要 `MNEMO_MAINT=0`** 这条护栏。

- **`mnemo src check`：采集覆盖自查**。以前 `src ls` 只列**已登记**的源，于是"这个 harness 没接"
  和"接了但一条数据都没进来"长得一模一样。现在对每个已知 harness（pi / claude / codex）报四件事：
  默认根在不在、有多少**可采集文件**（`agent-*.jsonl` 子代理转录与 0 字节文件不算）、有没有登记、
  库里多少会话，并给出下一步命令。本机实测：pi 522 在用、claude 可采内容 0（8 个文件里 2 个空、
  6 个是子代理 scaffold）、codex 目录不存在。`doctor` 只加一条**硬缺口**告警（目录有文件、库里 0 会话）。
- **注入多一行"结论"（`MNEMO_PRIOR_FACT`，默认 0.3）**：给**已经被召回的会话**补一条它自己的结论
  （`  结论：…`），来源是 `facts` 表（模型抽取的 active 事实，需先 `mnemo fact index` 建向量）。
  **只补充、不引入新会话** —— 这是 R1 判负后的修法：用语义把"全库最像的结论"顶进注入会带进错会话的
  错结论（12/58 真值、39/58 错会话），还会挤掉两条片段（会话命中 45→43）。
  实测（R1b）：注入会话命中 45/58 不动、字节 +25 B、结论来自真值会话 13/58（精度 24%→50%）、
  `inject-notes` 逐字节不变；命中会话有事实时才多付一次 embedding（≈25 ms）。
  结论行的正文优先用**出处事件的原文句子**（`facts.event_ids` → 挑"内容被该结论覆盖最多"的那句，
  保留句末标点、清掉 Markdown），挑不到才退回模型改写句 —— 期望事实在真值会话事件里 **57/58**
  能逐字找到，而注入里原本只有 1/58 出现。与卡摘要重复的结论行会跳过（20→15 条、35% 是同一句话两遍）。
  回滚：`MNEMO_PRIOR_FACT=0`（连 embedding 都不发）。
- **`mnemo fact index` / `mnemo bench factlane`**：前者给 active 事实建向量（幂等，796 条 ≈23 s，
  换 embedding 模型自动整表重来），后者是这条路的判据 —— `bench inject` 的"事实命中"是子串判定，
  与 facts（改写句）字面重合 0%，量不了它。**重建事实后要重跑 `fact index`**。
- **`bench eval` 会警告"重排降级"**：重排服务超时/不可用时召回一直静默放行原顺序（这是对的，
  每轮都跑的路径不能被增强通道拖死），但数字长得像"算法变差"—— 实测同一份集在服务被灌满时
  从 23/25/27 掉到 20/24/27、p95 649 ms。现在每次评测统计降级次数，>0 时表头打一行警告。
- **`MNEMO_RERANK_TEXT`（默认 `snippet`）**：重排文本可切到会话卡结论骨架（`card` / `card+snippet`）。
  **实测强负**（同 240 B 下 @1 23→6），旋钮留着下次重试直接开；`MNEMO_RERANK_DOC_BYTES`
  的 240 也确认是曲线峰（120/180/300/480 → @1 20/21/22/20）。
- **主动查询终于能被统计了**：CLI `recall`（含 `--json`、`--mode`、零命中）与 MCP 的
  `recall/context/orient/deep` 都把查询记进 `feedback.jsonl`（再由 `maintain` /
  `feedback --drain` 落到 `query_log`，`mode=recall`）；新增 `recall --no-log` 给压测/调试。
  以前这条路一次都不记（只读连接上 `LogQuery` 是空操作、CLI 不带 `--mode` 不进记账分支），
  于是"主动查询≈没发生"其实是测量缺口 —— 实测真实调用是 **42 次 / 31 个会话**。
- **`mnemo bench label`：给评测集里的 `label_issue` 补 reason**。三套集原有 328 条
  "真值有问题、不进分母"的条目，**没有一条写着当初为什么标** —— 分不清"真值确实脏"和
  "为了让数字好看而偷偷摘掉"，分母从此无人能复核。新命令用现库重新判一次并分类写回
  （`dup:N` / `noquery` / `gone` / `contam` / `pseudo` / `stale`），默认 dry-run、`--apply` 才写、
  写前备份（已有 `.bak` 时改带时间戳，不覆盖上一次的原始集）。`bench verify` 会警告缺 reason 的条数。
  **不改分母、不改任何评测结果。** 本机实测：needles `dup 201 / noquery 58 / stale 4 / contam 3`、
  paraphrase `noquery 32`、xling `dup 19 / noquery 11`（`stale` = 复检通过，需人复核）。
- **`mnemo feedback` 的两个分母修对**：零命中只数主动查询侧（不再把 639 次注入里的 84 次空注入
  算成"召回零命中 100%"），空注入率单独报；`doc`/`ent` 与 `digest` 口径一致不计入召回。

- **注入采纳率（`mnemo feedback adopt`）**：回答"注入的东西后来到底有没有被用上"。
  注入时多记两样东西（当前会话 id + 注入文本的判别片段，`inject --session <id>`），
  统计时在同一会话**注入之后**的 assistant 事件里找那些片段。零模型、可解释、按笔记/会话分层。
  口径偏高（同主题继续讨论会天然复述），看趋势与分层差异比看绝对值有意义。
  pi 扩展升到 v4：自动传 `ctx.sessionManager.getSessionId()`，装完**重启 pi 生效**。

## v0.3.0 · 2026-12-01

次版本：召回侧四条通道转正（重排 / 页通道 / 覆盖率打分）+ 多证据评测（R@8），
外加一条**把基准报高**的口径修正。

### 用户看得见的变化

- **本地 cross-encoder 重排（A1，`MNEMO_RERANK_URL`，默认关）**：把召回的头部交给本地
  reranker（llama.cpp `/rerank`）重排名次。只动名次、不扩候选、服务挂了/超时一律放行原顺序。
  实测：中文复述集 hit@1 **14→19**、精确集 needles 635→637，xling/notes-20/en-80/en-holdout
  与两套注入一位不变；中文查询 p50/p95 从 47/78 ms 升到 241/376 ms。
  两道量出来的闸门：**只对中文查询生效**（英文集全开时 en-holdout 37→26）、
  **首名已有词法命中就不重排**。
  服务端的坑也记进文档了：同一个 GGUF，`-ngl 0 -t 4` 是 20 段 12.4 s，`-ngl 99 -t 8` 是 0.6 s。
- **多证据评测：`expect_sessions` + R@8**。评测集现在可以声明"一个问题的真值散在好几个会话里"，
  `bench eval` 的表格多一列 **R@8 = 前 8 名里读到的真值会话 / 应读到几个**（单真值集是 `-`）；
  `bench needles --multi` 从**页**的关键词组合造这类集，`bench verify` 对它们换一套判据
  （会话还在不在、还提不提证据词，而不是"真值唯一"）。本机基线：21 条、平均 5.3 个真值会话、
  hit@1/3/8 = 10/16/19、**R@8 = 0.65** —— 只看 hit@k 是看不见这 35% 缺口的。
- **注入块的摘要更完整**：首条改用 440 字节的引言（原来是每条一刀切 120 字），后面两条 160 字节，
  而且预算不够时**先砍摘要、不丢条目**（短 id 总是留着）。实测 `en-facts-v2` 事实命中 12→**24**、
  会话命中 45/58 不变；`en-holdout` 事实 35→36、`inject-notes` 9/10 不变；八套召回集一位不动。
  顺手修了结论段被切在句子中间的问题（段正文自带的 ` / ` 不再当分段符）。
- **`bench inject` 的默认预算跟线上对齐（800 → 1200）**：以前它的默认值比 `inject` 自己的默认值
  低，导致体检里的注入趋势一直在量一个线上不存在的口径；记录里也加了 budget 字段，
  预算变了只报“口径变了”，不报假趋势。
- **R@8 进落库与趋势（schema v16）**：以前 R@8 只在 `bench eval` 的表格里打印一次，
  `doctor` 和 `/trend` 看不见它 —— 而它正是“平均只读到 65% 证据”这个新盲区的唯一指标。
  现在 `--save` 会把它写进 `bench_results.r8`（单真值集存 NULL），`doctor` 的成绩行、
  `/trend` 的最新成绩表与趋势历史（`trend/bench.jsonl` 的 `r8` 字段）都带上它。
  顺手修了一个口径 bug：`--save` 现在把 `set_path` 统一存**绝对路径**
  （历史记录一直是绝对路径，混着存会让同一套集在体检里变成两行）。
- **笔记排序：跨项目降权从 0.5 放宽到 0.75**（`MNEMO_NOTE_OFFPROJECT`）：同一个主题在两个项目各有
  一条笔记时，别的项目的笔记不再被砍掉一半 —— 实测 `notes-20` hit@1 **8 → 10/10/10**、
  笔记注入命中 **9/10 → 10/10**，而"跨项目易混集"（201 条）仍保住大部分名次收益（@8 92→83，
  对比不降权的 69）。八套其它召回集一位不动。
- **`bench eval` 的 project 口径与线上对齐**（`--project`，默认取当前目录名；落库多一列 `project`）：
  以前 bench 用空 project，而线上用目录名 —— 实测 `notes-20` 差 **2 条**，也就是说**对外公布的笔记类
  成绩一直被报高**。现在 `doctor` / `/trend` 的成绩行会带上 `project=xxx`；`--project=""` 可复现旧口径。
- **`mnemo db refill-inline`（新命令，可选）**：把被内联上限截断的长事件尾巴从 `event_blobs`
  取回、重新截到 `--max` 后写回正文并同步三张索引（fts/trgm 走触发器、contentless 的 cjk 手写）。
  **无损、幂等、可重复跑**，但实测在本机语料上是负的（needles hit@1 −3、multi-pages R@8 −0.02、
  库 +21%），所以不进默认流程 —— 它是"想试的人自己试"的工具，不是行为变更。
  顺手修了个真 bug：`doctor` 的"卡在 2048"统计用字符数比字节数、还漏了边界余量，
  本机少报 16 倍（报 2100，真实 **33241 条 / 14.6%**）；告警文案也改成实测结论。
- **三个实验旋钮（默认全关，行为一位不变）**：`MNEMO_RERANK_INJECT_TOPN`（注入路径重排，
  实测负）、`MNEMO_COV_LANE_W`（会话级覆盖 lane，实测打平）、以及配套的 `MNEMO_COV_LANE_MAX/MIN`。
  三者都带端到端测试，留给以后再试时直接开旋钮，不用重写。
- **页通道（`MNEMO_PAGE_EXPAND`，默认开）**：多证据问题的答案散在同一个页的成员会话里，
  这条通道在查询命中一个页时（两个闸门：**词数 ≥2** 落在页的 question+keywords、
  **且最佳页领先次佳页 ≥2 个词**），把该页成员按页内 weight 补进头部（保留前 2 名不动）。
  实测 `multi-pages` 的 **R@8 0.63 → 0.92**（分阶段：成员补齐 0.78 → 边际闸 0.83 → 评测分母清理后 0.92），
  九套召回集与两套注入一位不动，假阳性保持 0。**只放词数闸不放边际闸**会抢真答案名额
  （en-80 hit@8 54→50、en-holdout 50→45），所以边际闸是默认行为、不是可选项。
  `MNEMO_PAGE_EXPAND=0` 可完全回滚。
- **覆盖率打分（`MNEMO_COV_SCORE_W`，默认 0.5）**：多证据问题的真值常常只含查询里的**部分词**，
  而词法路是事件级全词 AND —— 这类会话以前进不了池，或进了池也排在 15~20 名。
  现在头部 40 个会话的分数量上因子 `(1-w)+w·实词覆盖`，覆盖得越全越靠前。
  实测 `multi-pages` 的 **R@8 0.91 → 0.95**（hit@1 11→14、hit@3/@8 19→20），
  八套其余召回集与两套注入**逐位不变**（假阳性仍为 0），多证据题 p50 10→21 ms。
  闸门：2~4 个实词、不带问号（问号查询仍走原有的覆盖重排）、不含路径/标识符形状字符、
  注入路径不参与。`MNEMO_COV_SCORE_W=0` 可完全回滚。

## v0.2.1 · 2026-11-30

小版本：关系通道**默认打开**（过门），外加一个体检误报的修复。

### 用户看得见的变化

- **关系通道默认开**（`MNEMO_NOTE_REL_W=0.9`）：某条笔记被召回时，与它**声明过关系**
  （`supersedes` / `depends_on`）的另一条会被带进候选，分数跟在源后面（不超过最高分的 0.9 倍）。
  实测（固定题集 72 题、20 对关系）：救回 8 对、0 对变差，McNemar p=0.0078；八套集零损伤
  （needles 635/642/642、en-80 40/49/53、notes-20 / xling / paraphrase 全部不变）、
  反例集误召不变、延迟 +0~4 ms。设 `MNEMO_NOTE_REL_W=0` 关闭。
- **`mnemo doctor` 不再误报仓库记忆**：`--scope repo` 写的笔记故意存仓库根的绝对路径
  （归一会让两个同名仓库的记忆混在一起），以前会被当成"还没归一"的脏数据一直催。
- 声明关系覆盖率过了 15% 目标后，`doctor` 的提示改成"已过 15% 目标"。

## v0.2.0 · 2026-11-30

这一版的主题是**关系**：笔记之间可以“声明关系”（带证据），而不是事后从摘要里猜；
顺带把 schema 的升级方式从 14 段增量迁移收成单一基线。

### 用户看得见的变化

- **`doc find` 变准**（A1，零模型，base 档可用）：打分从自算余弦换成 FTS5 `bm25`（带字段权重）
  + 测试/夹具文件与目录页降权 + 章节面包屑 + 路径列。`doc-30` hit@3 9 → 15。
- **跨语言文档检索**（A2，pro 档新能力 `doc-vector`）：文档段 int8 向量 + 两路加权 RRF，
  只在 `doc find` 内部融合。`doc-30` hit@3 **15 → 20**、hit@8 18 → 27，跨语言那 8 条 1/8 → 5/8；
  代价是 p95 3 → 64 ms（本机 0.6B 单次请求本身 ~35 ms）。`MNEMO_DOC_VECTOR=0` 退回纯 FTS，
  输出与 A1 逐字节一致。三条新命令：`vector build --kind doc` / `vector stats --kind doc` /
  `doc vector clear`，`maintain` 会顺手做增量。
- **前端/事实/笔记/卡片的 `project` 归一化补齐**（B0）：以前写路径存裸路径（`/Users/…/mnemo`），
  比较侧是精确匹配 → `--project mnemo` 一条都匹配不到。现在写路径统一过 `Normalize`，
  存量用 `db normalize-projects --apply` 回填（`--revert` 可回滚）。
- **实体层**（B1/B1.5，零模型）：`mnemo ent find/ls/stats/graph` —— 端口、路径、包、命令、
  env 键、模型名六类形态实体 + 共现边。不参与召回排名、不进 MCP 工具面。
- **笔记之间的「声明关系」**（v15）：写结论的时候顺手说一句关系，比事后从摘要里挖准。
  `mnemo note add --rel "supersedes:37" --evidence "…"` / `mnemo note accept <id> --rel …` /
  `mnemo note rel <src> <kind> <dst>` / `mnemo note rels <id>`（也看声明边覆盖率）。
  `note review` 过 pending 时会提示“相关 #N”，accept 时可以直接 --rel。
  类型闭集：`supersedes`（顺手把目标标成被取代）/
  `contradicts` / `depends_on` / `derived_from` / `related`。**声明边必带证据**，且不会被
  `note links --build` 重建、也不会被模型判定覆盖。不参与召回排名（先让通道存在）。
- **关系通道默认开**（`MNEMO_NOTE_REL_W=0.9`）：某条笔记被召回时，与它**声明过关系**
  （`supersedes` / `depends_on`）的另一条会被带进候选，分数跟在源后面（不超过最高分的 0.9 倍）。
  实测：固定题集 20 对关系里救回 8 对、0 对变差（McNemar p=0.0078）；八套集零损伤
  （needles 635/642/642、en-80 40/49/53、notes-20 / xling / paraphrase 全部不变）、
  反例集误召不变、延迟 +0~4 ms。设 `MNEMO_NOTE_REL_W=0` 关闭。
- **注入里标出“结论相反”**：一条笔记命中时，若它与人声明过 `contradicts`，注入里会跟一行
  `⚠ 与 #N 结论相反（已声明，需人裁决）`。只收声明边 —— 模型判的矛盾不进注入（库里真实
  存在误判）。`MNEMO_NOTE_CONFLICT=0` 关；`mnemo doctor` 会报声明边覆盖率（目标 15%）。

### 内部/口径

- schema 归成**单一基线**（2026-11-30）：删掉 14 个 `schema_vN.sql`，只剩 `schema.sql` +
  `ensureColumns` 幂等加列 + 补建缺对象。升级只兼容**上一版**库（测试 fixture 就是上一个版本的
  `schema.sql`），更老的库不再保证能升。改 schema 的流程变成：改 `schema.sql` +
  改 `ensureColumns`（或加一次性 fixup）+ `SchemaVersion++`。
- schema v15（只加列：`note_links.origin/evidence/why/stale`）。升级前自动快照。
- schema v16（只加列：`bench_results.r8`）。升级前自动快照。
- `mnemo doc find --format json` 的输出从裸数组变成对象（`{"vector":…,"hits":[…]}`）：
  向量路被跳过时必须能看见**为什么**（`timeout|unconfigured|notbuilt|tier|shape`）。

## v0.1.0 · 首发（2026-11-29）

本地优先的 agent 记忆层，第一次发布。产物是纯静态二进制（五平台 + Windows zip，均 ≤20 MB），
解包后 `mnemo setup` 一条命令即可接进 pi / Claude Code / Codex。

### 它解决什么

会话记录是纯文本日志，`grep` 能回答"某个词在哪出现过"，回答不了"那次我们为什么这么定"。
mnemo 把会话记录索引进一个 SQLite 文件，用一条 MCP 工具把下面这些找回来：

| 问题 | 入口 |
|---|---|
| 那次为什么这么定 | `reflect`（抽取式摘要 + 笔记/页/过程三级证据，零模型） |
| 同一件事现在是什么状态（改过几次） | 事实层双时间轴，`fact ls --at 2026-03` |
| 这周定下了什么 / 交给谁 | `recap` · `brief` · `handoff` · `wip` |
| 这一行代码是谁、为什么改的 | `blame` · `trail` · `origin`（sha → 会话 → 那句提问） |
| 上次这个报错怎么修的 | `friction`（按错误指纹聚类）+ `fix` |

### 两档

- **base（默认）**：召回全程不调模型、不联网，就是一次 SQLite 查询。
  needles-950 上 p50 12 ms / p95 55 ms；`setup` 完就能用，零配置。
- **pro**：多一层 embedding（本机 0.6B 或任意 OpenAI 兼容端点），主链路 p50 14 ms。
  两档召回同跑的差别只在复述类：中文复述 5/13/18 → **10/21/27**，英文复述 26/34/42 → **29/41/47**；
  精确标识符、跨语言、笔记层一条不动。

要花模型钱的能力（`--deep` 重排、笔记改写、事实抽取、模型写页）全部是**离线两段式**：
`export` → 你自己的批处理 → `import`，运行时一秒都不花；且默认关。

### 已知短板

- **复述类靠离线腿**：中文靠合成问、英文靠关键词通道，都要先跑一次模型铺数据
  （`synth export` → 批处理 → `synth import`）。base 档没有向量，这两条就是承重墙。
- **`--deep` 很贵**：≈16 s/查询，只能显式调用或离线预热（`mnemo deep cache`）。
- **长会话画像会平均**：过表达是真信号，压它反而掉分（试过，已回滚）。
- **不做的方向**：知识图谱、让向量做主判据、把文档命中混进会话排名、定时任务 ——
  理由与数字见 `docs/设计取舍.md` 与 README §九。

### 安装

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh | sh
# Windows
iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 | iex
# 或从本页产物手动装：校验 SHA256SUMS 后取里面的二进制
```

`mnemo setup` 会探测本机的 pi / Claude Code / Codex 会话目录，登记来源、跑首索引、
把 MCP 配置幂等地写进已装的 harness（改前备份 `.mnemo.bak`），最后体检。

### 升级

换掉二进制就行，库由二进制自己升（`PRAGMA user_version` 迁移链，一版一段增量 SQL）。
要改库时会先做 `VACUUM INTO` 一致快照（保留最近 2 份），快照失败就不迁移；回滚 = 把快照拷回原位。

### 这一版的口径说明

- 评测集不随仓库发布（从真实会话造，含个人路径与标题）；要复现就在自己的语料上
  `mnemo bench needles` 造一份。别人的分数只在分母相同时才有意义。
- 文档里出现的 `858/783`、`669/674` 等旧数字是 2026-11-28 真值清洗**之前**的分母，
  只能比"同一行内的相对变化"；当前基线见 README §四。
