# 笔记边「结论相反」判定验收台（accept-notejudge）

`note_links` 的 `contradicts` 边由模型判（两段式，mnemo 自己不调模型）。单测只能证明
"判定结果写进去了"，证明不了"判得对" —— 这个验收台造 30 组笔记对，走真链路，再按判分。

## 跑

```bash
MNEMO_LLM_ENDPOINT=https://api.example.com/v1 \
MNEMO_LLM_MODEL=<model-id> \
MNEMO_LLM_KEY=<key> \
bash scripts/accept-notejudge/run.sh
```

约 30 次模型调用，全程在临时库里跑。

## 组别与判分

| 组别 | 数量 | 通过线 |
|---|---|---|
| 真相反（同一件事、结论方向相反） | 20 | 判成 `contradicts` ≥ 15 |
| 互补（同方向：换维度、更具体、讲前提） | 10 | 误判成 `contradicts` ≤ 2 |

判"不矛盾"的对会留 `kind='compatible'` 标记，下一轮不再花模型调用；判"相反"的原地升级成
`contradicts`（一对笔记在 `mnemo note links <id>` 里只出现一次）。

## 2026-11-28 实测

teleai/xing4.1-preview：**召回 20/20，误判 0/10**（四组改成"软措辞"、三组互补改成"更接近"后再跑仍满分）。

注意样本是**合成**的：真实库里的矛盾往往夹在两个项目、两个时间点之间，写得远没有这么规整。
这条边目前**不参与召回排序**（只用于展示与将来的演化推理），要不要进排名得先量全量评测集。
