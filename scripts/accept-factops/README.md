# 事实层「四种结局」验收台（accept-factops）

`mnemo fact build` 的写路径是四种结局：**add / update / delete / noop**。
对错没法靠单元测试证明（单测喂的是人造 ops）；真问题是**模型看见现有事实后会不会选对**。

这个验收台造 30 组"同主题前后变化"的真实会话，走 mnemo 自己的两段式（export → 端点通道 → import），
再按库里的结局打分。

## 跑

```bash
MNEMO_LLM_ENDPOINT=https://api.example.com/v1 \
MNEMO_LLM_MODEL=<model-id> \
MNEMO_LLM_KEY=<key> \
bash scripts/accept-factops/run.sh            # 默认目录 /tmp/accept-factops
```

- 约 60 次模型调用（30 组 × 前后两轮），端点必须是 OpenAI 兼容 chat（`llm_endpoint` 通道）；
- 全程在一个临时库里跑，不碰 `~/.mnemo/mnemo.db`；
- 依赖 `go`（造数与打分用 `go run`，复用 `internal/store`）。

## 组别

| 组别 | 数量 | 前一轮 | 后一轮 | 期望 |
|---|---|---|---|---|
| update | 10 | 主题 A 的说法 | 同一主题换了说法 | `update` |
| delete | 8 | 主题 B 的说法 | "不做了，没有替代" | `delete`（主题归零，`fact stats` 报"已关闭主题"） |
| noop | 6 | 主题 C 的说法 | 复述同一条结论 | `noop` |
| add | 6 | 主题 D 的说法 | 引入新主题 E | `add` |

判分不靠 subject 文本（模型自己起名，两次不一定一样），靠 claim 的 bigram 覆盖率（≥0.5 算同一件事）。

## 通过标准

1. 四种结局**各 ≥ 80%**；
2. 零 active 的主题**只能来自 delete 组** —— 没有 delete 依据的"主题悄悄消失"一律判错
   （记忆层最典型的静默失效）。

## 踩过的坑（改验收台之前先读）

- **"现有事实"必须按与素材的相关度取**：按"最近 30 条"取时，本次要改的那条旧事实早被挤出去了，
  模型只看见素材 → 全判 `add`（首轮 8 组 delete 全军覆没就是这个原因）。
- **delete 的守卫不能是"主题只剩一条就拒"**：同 subject 恒只有一条 active，那样 delete 永远不可达。
- **`valid_at` 必须取会话时间**：用回写时刻会让"回填历史"把三月的旧决定写回成当前状态
  （第二轮部分失败后重跑，就出现过旧结论盖掉新结论）。
- 端点通道单条超时不要拖垮整批：`runBatch` 已改成写 `{"i":n,"ok":false}` 继续，
  已成功的照常回写（下一轮待处理里还会有失败那条）。
