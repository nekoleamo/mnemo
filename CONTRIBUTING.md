# 贡献指南

> 这个项目先是给自己用的记忆层，所以下面几条不是客套 —— 每一条都对应一次真实踩的坑。

## 跑起来

```bash
go build -trimpath -ldflags="-s -w" -o ./bin/mnemo ./cmd/mnemo
go vet ./... && gofmt -l . && staticcheck ./... && go test ./...
```

CI（`.github/workflows/ci.yml`）跑同样这四条，两个平台：`ubuntu-latest` 与 `macos-latest`。
**提 PR 前请本地全绿**；`gofmt -l .` 有输出就是没格式化。

> **staticcheck 的版本要与 Go 版本配对**。旧版 staticcheck 读不了新 Go 的导出数据，报的是
> `internal error in importing … export data version 5 is greater than maximum supported version 2`，
> 不是代码问题；装了也不报错就会变成"本地静默跳过、CI 才发现"（v0.3.0 就这么返工过一次）。
> 现在 CI 固定 `staticcheck@2026.2.2`（配 Go 1.27），本地装同一个版本：
> `go install honnef.co/go/tools/cmd/staticcheck@2026.2.2 && staticcheck -version`。

## 跑测试的两个坑（都踩过）

```bash
go test ./...        # 25 包全绿，全量约 60 s
```

1. **测试绝不能真的跑后台维护**。`inject`/`mcp` 路径里有"顺带维护"的 spawn（`Setsid` 脱离），
   用例走到那里就会拉起一个继承真实 `$HOME` 的 `mnemo maintain` 子进程，开始索引你本机的
   `~/.pi/agent/sessions`。2026-11-27 实测：一次 `go test ./cmd/mnemo` 留下 **86 个**这样的孤儿、
   合计 **约 600% CPU**（6 个核跑满），表现是"一改代码整机卡住"。现在 `TestMain` 钉住
   `MNEMO_MAINT=0 / MNEMO_AUTODETECT=0 / MNEMO_REFRESH_DERIVED=0`，**别删那三行**（有守卫用例盯着）。
2. **不要并行跑多个 `go test ./...`**。每个包会起自己的测试二进制，叠加起来同样是几个核；
   要并行看结果就用 `go test ./... -p 4`。

## 改行为要带证据

这个仓里绝大多数默认值是量出来的，不是拍的（方法论与**已被验证无效的方向**在
[`docs/方法-评测与调参.md`](docs/方法-评测与调参.md)）。所以：

- **改召回/排序/权重/门限**：给出改动前后的指标，至少覆盖 `needles-950`、`paraphrase-60`、
  `xling-69`、`notes-20`、`en-80`、`en-holdout`。单集单指标变好不算数 —— 有过"复述涨了、笔记塌了"的先例。
- **新增能力通道**：在 `internal/tier` 登记它要不要模型。base 档的承诺是"全程零模型"，
  这条边界是可枚举、可测试的，不要绕开。
- **负结果也要写**：被否决的方案写进 [`docs/方法-评测与调参.md`](docs/方法-评测与调参.md) §三，标清"别再重试"。这比只记成功更有用。

## 两条硬约束

1. **base 档零模型**：默认配置下召回不联网、不常驻服务、不调模型。
2. **不打印评测题面**：评测集是从真实会话造的题；题面一旦落进会话或文档，那套集就永久被污染。
   写文档后用 `python3 scripts/scrub-eval-from-docs.py --dry` 自检（应报 0 处）。

## 代码风格

- 中文注释，解释**为什么**（踩过的坑、被否掉的做法），不复述代码在做什么。
- 优先标准库与已有的 6 个直接依赖（`modernc.org/sqlite`、`cobra`、`klauspost/compress`、`yaml.v3`、
  `BurntSushi/toml`、`golang.org/x/sys`）。新增依赖需要在 PR 里说明为什么标准库不够。
- 界面（`cmd/mnemo/ui/`）不引前端框架、不引 CDN：模板 + 原生 JS + `go:embed`，`go build` 即用。

## 提 issue

带上：`mnemo version`、`mnemo doctor` 的输出（会脱敏，但请自己扫一眼有没有不想公开的路径）、
以及最小复现命令。造数据请用 `mnemo ingest` 灌假数据，别贴真实会话原文。

## 不随仓库分发的三样

`.gitignore` 里有注释，别以为 clone 时少文件了：

| 不分发 | 为什么 |
|---|---|
| `mnemo.db` | 会话原文是本机隐私；`mnemo index` 从你自己的 harness 目录重建 |
| `bench/golden/*.jsonl` | 评测集从**真实会话**造，含个人路径和会话标题；生成器在代码里（`mnemo bench needles`） |
| `dist/`、`bin/` | 发布产物；`scripts/package.sh` 一条命令重造，CI 跑的也是同一条命令 |

## 提交前

```bash
go test ./...                        # 全包全绿（全量约 60 s）
go vet ./... && staticcheck ./... && gofmt -l .
bash scripts/package.sh v0.2.0       # 五平台 tar.gz + Windows zip + SHA256SUMS → dist/（超 20 MiB 会 fail）
```

新增召回通道前先读 [docs/方法-评测与调参.md](docs/方法-评测与调参.md) §三（已验证无效的方向，别重开）；
改权重或阈值要写清「先验 + 校准流程」，不能只写一个数；
改行为要跑全量评测集 + `bench inject --save` + `bench verify`，**两档各跑一遍** —— 口径没变才算没变。
