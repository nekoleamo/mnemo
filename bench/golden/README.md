# 评测集说明（为什么仓库里没有 .jsonl）

本机这个目录放着自带真值的评测集（`eval-sets.txt` 是权威列表，当前在册 10 套），但**它们不入库**（`.gitignore` 里排除了 `*.jsonl`）：

| 文件 | 条数 | 由谁生成 | 内容 |
|---|---|---|---|
| `needles-950.jsonl` | 950 | `mnemo bench needles` | 从历史事件里抽「只被一个会话碰过的路径 / 标题 / 报错关键行 / 命令」，每条自带真值 |
| `paraphrase-60.jsonl` | 60 | 手工改写（标题 → 换说法的人话问句） | 复述类，考"换了说法还能不能找到" |
| `xling-69.jsonl` | 69 | 手工挑 + 回填真值 | 中文提问 ↔ 英文标识符的交叉语言查询 |
| `queries.jsonl` + `slices.jsonl` | 30 + 40 | 手工整理 | 最早的人工基线，`verify_golden.py` 自检用。**2026-11-29 起退出 `eval-sets.txt`**：30 条里 27 条真值不唯一（"记忆""构建"这类 2 字题面，档案自己写着"42/109 匹配"），hit@1 结构性无意义；文件留着当延迟样本，但不再计入分母 |
| `en-80.jsonl` | 60 | `scripts/gen-en-set.py`（免费通道生成英文提问） | 英文复述类，考"跨语言：中文记忆 + 英文提问" |
| `en-holdout.jsonl` | 60 | 同上 + `--facts`（问句用 Spark，关键词用 GLM，模型/风格/画像都错开） | 样本外验证：会话与 en-80 不重叠，带 `expect_facts` 量注入事实命中 |
| `doc-30.jsonl` | 30 | 手工挑 + 回填真值（`scripts/verify-doc-golden.py` 守漂移） | 文档层评测（`mnemo bench doc`）：真值是**文件**而不是会话。四类：释义 12 / 跨语言 8 / 文件定位 4 / 精确串 6。一条形如 `{"q":"向量超时怎么配","kind":"释义","rel":"docs/环境变量.md","phrase":"MNEMO_VECTOR_TIMEOUT_MS"}`；`phrase` 只给校验脚本用，**不参与排名** |
| `beam-long-30.jsonl` | 30 | `scripts/gen-beam-long.py`（从快照生成） | BEAM 风格长程子集（P6）：真值只取最老的一半会话，查询词是只在该会话出现过的稀有标识符；`bench verify` 的唯一真值判据同样适用。外部 Supermemory BEAM 风格数据用 `scripts/eval-ext.py --dataset beam` |

**不发布的原因**：这些集合是从真实会话里生成的，query 文本里带着个人绝对路径、会话标题（也就是你在做什么），
而 `expect_session` 是本机会话 id——对别人来说既无法复现，又把你自己的历史公开了。发布评测数据没有隐私豁免。

`exclude-sessions.txt` 同理**不入库**（本机现役条目见该文件；数量随新出题会话增长，**别在文档里钉死一个数**）：它是"出题/分析会话本身"的排除名单，
一行一个 session id 或 8 位前缀，`#` 开头是注释。判据是"这些会话的正文里逐字出现过至少两条评测问题"——
它们会把题面当语料带进召回，历史上造成过假反转。**自己的名单自己攒**：

```bash
./bin/mnemo bench contaminate --db ./mnemo.db --set bench/golden/queries-v2.jsonl \
  --exclude-file bench/golden/exclude-sessions.txt   # 报出"该加进名单"的会话
```

三条约定（2026-12-10 加，都是踩过的坑）：

1. **年份分节**：现役表按年份加注释分节（`# --- 2026 ---`），由**人工**维护；解析器只跳 `#` 行与空行，
   分节不影响排除条数。`bench verify --append-excludes` 只往表尾追加，不自动找年份节。
2. **归档**：医生体检（`mnemo doctor`）会报「僵尸排除条目」= 按前缀在当前库**查无此会话**的条目。
   归档只人工执行（`mnemo bench verify --archive-excludes`，默认 dry-run，加 `--apply` 才写）：
   搬进 `exclude-sessions.archive.txt`，每行自带 `<id>  # 归档日期 · 原注=… · 当期条目数=N` 上下文
   （表不入库，git log 追不到当时口径，这行注释是唯一线索）。**软删（`deleted_at` 非空）不算僵尸**——
   行还在、源文件可能被游标重写回，只报不搬。
3. **`.gitignore` 用精确名的陷阱**：规则原来只写了 `bench/golden/exclude-sessions.txt`，
   实测 `git check-ignore bench/golden/exclude-sessions.archive.txt` 返回 1（未被忽略）——
   归档文件一建就会被 git 跟踪，把真实会话 id 提交进公开仓（2026-11-28 清洗移出的正是它）。
   现在规则是 `exclude-sessions*.txt*`，且 `scripts/check-docs-consistency.py` 第 9 项会拦"手滑 add"；
   `--archive-excludes` 在规则未覆盖时直接拒绝运行。

## 怎么得到你自己的评测集

```bash
# 1. 造主评测集（path/title/error/cmd 四类真值 + nohit 假阳性检查）
./bin/mnemo bench needles --db ~/.mnemo/mnemo.db --out /tmp/my-needles.jsonl

# 2. 跑
./bin/mnemo bench eval --db ~/.mnemo/mnemo.db --set /tmp/my-needles.jsonl

# 3. 人工基线（session_id 是否真实存在、slice 是否真出自该会话）
python3 bench/golden/verify_golden.py --help
```

`bench needles` 的原理：**只取真值唯一的样本**——某个路径只被一个会话碰过、某句报错只在一次会话里出现，
这样"命中它"就等于"找对了会话"，不需要人工标注。这是我们能在不等真实使用的情况下做调参的原因，
也是 `docs/方法-评测与调参.md` 里所有调参纪律的来源。

换成你自己语料后，绝对数值会不同（语料规模、中英比例、命名习惯都会影响），
但文档里的**相对结论**（哪条路有效、哪条路零收益）才是要参考的部分。

## reflect 判据集（`reflect-*.jsonl`）

答案层（"当初为什么这么定"）的判据：跑 `mnemo bench reflect --set ...`。

```jsonl
{"q":"为什么事件去重键不是全局唯一","kind":"决策","expect":["note:3","note:71"]}
```

- `expect` 是**或**关系：同一条决策常常既有笔记也有一条事实（note:12 与 fact:273 说的是同一次退役），
  命中任意一条就算找到。真值不唯一不等于错（`queries.jsonl` 退场的教训）。
- 判的是**证据包里有没有、在第几条**：`证据@1/@3/@8` 与 MRR；同时报"平均证据数"看有没有乱塞。
- 这类集的作用是**防退化**，不是"证明系统很强"：题是我按当天库里的决策出的，
  只要 `MNEMO_REFLECT_RELAX=0`（退回老闸）就应当明显掉分 —— 不掉说明这个集测不出东西。

## memory：记忆层判据（`mnemo bench memory --set memory.jsonl`）

判的是"结论层"本身：该被召回的召回了吗、**已经作废的还会不会被当成证据递上去**、错的能不能被 `note verify` 挑出来。
召回集（needles/paraphrase/notes-20）判的是"找不找得到会话"，判不了这三件事。

一行一条：

```json
{"expect":"hit","q":"沙箱外跑构建怎么办","ref":"note:12","why":"正确结论要能被用上"}
{"expect":"miss","q":"沙箱外跑构建没关系吗","ref":"note:37","why":"已作废的结论不许再召回"}
{"expect":"issue","note_id":37,"code":"orphan","why":"来源会话没了，verify 该挑出来"}
```

- `hit` / `miss` 必须带 `q` 与 `ref=note:<id>`；`issue` 必须带 `note_id` 与 `code`
  （`orphan` / `stale-path` / `quote-mismatch` / `unverified`）。
- 指标：`hit@1/@k`（分母 = hit 题数）、**歧视力**（分母 = miss 题数，出现即"错误记忆仍在被使用"）、
  检出率（分母 = issue 题数）、孤儿率（accept 结论里来源会话已不在的比例，不需要题、直接量库）。
- `miss` 题是这套集的核心：写一条"题目字面能匹配但结论已被取代"的题，看它会不会冒出来。
  一个只会"多召回"的系统在这里会全线失败。
- 与其它集一样**不入库**（含真实会话原文）：自己造一份，`--set` 指过去。

**固定集由库现状生成（`bench memory-gen`）**：

```bash
./bin/mnemo bench memory-gen --db ./mnemo.db --out bench/golden/memory-40.jsonl
./bin/mnemo bench memory --db ./mnemo.db --set bench/golden/memory-40.jsonl   # 周任务里已接
```

- 来源：`hit` ← `accepted`（优先“有引文且核验过”的，题面用引文原话）、`miss` ← `rejected`/`superseded`、
  `issue` ← `note verify` 当前真能挑出的 `orphan`/`stale-path`（挑不出就是 0 条，会告警）。
- **抽样是确定性的**（按 id 等距，不用随机数）：同一份库跑两遍逐字节一致 —— 这是它能当基线的前提。
- **不要每轮重造**：重造 = 换题 = 基线作废（分母变了，掉一条分不清是代码改了还是抽样抖了）。
  真要换题时手动跑一次，并跟旧集并排看一轮差量。
