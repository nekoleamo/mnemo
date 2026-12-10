# 贡献指南

> 这个项目先是给自己用的记忆层，所以下面几条不是客套 —— 每一条都对应一次真实踩的坑。

## 跑起来

```bash
go build -trimpath -tags nofips -ldflags="-s -w" -o ./bin/mnemo ./cmd/mnemo
go vet ./... && gofmt -l . && staticcheck ./... && go test ./...
```

CI 跑同样这几条（ubuntu + macos）。`gofmt -l .` 有输出就是没格式化；staticcheck 要与 Go 配对
（CI 固定 `staticcheck@2026.2.2`，旧版报 `export data version` 这种假错，装错了也不提醒你）。

**跑测试的两个坑**：
1. **测试绝不能真的起后台维护**：`inject` / `mcp` 会 spawn 脱离的 `mnemo maintain`，继承真实 `$HOME`
   后开始索引你的 `~/.pi`（实测一次 `go test ./cmd/mnemo` 留下 86 个孤儿、约 600% CPU）。`TestMain`
   钉住 `MNEMO_MAINT=0 / MNEMO_AUTODETECT=0 / MNEMO_REFRESH_DERIVED=0`，**别删那三行**（有守卫用例盯着）。
2. **别并行跑多个 `go test ./...`**：每个包起自己的测试二进制，叠加就是几个核；要并行用 `-p 4`。

## 发版

维护者的发版清单在 [docs/发版检查.md](docs/发版检查.md)：发之前跑三条门禁 + 体积对账，发完核
GitHub / Gitee 两侧的 release 与 tap/bucket，最后重钉地板。**发完版必须重钉**（见该文档第 3 节）。

## 改行为要带证据

默认值大多是量出来的，不是拍的（方法论与**已验证无效的方向**见 [docs/方法-评测与调参.md](docs/方法-评测与调参.md)）。
改召回/排序/门限要给前后指标，至少覆盖 `needles-950`、`paraphrase-60`、`xling-69`、`notes-20`、
`en-80`、`en-holdout`，**两档各跑一遍**（只测 pro 会得出"某条通道可以删"的相反结论）；新增能力
通道在 `internal/tier` 登记它要不要模型；被否掉的方案写进上面那篇 §三并标"别再重试"。

## 四条硬约束

1. **base 档零模型**：默认配置下召回不联网、不常驻服务、不调模型。绕开它要给出评测数字。
2. **不打印评测题面**：评测集从真实会话造，题面落进文档那套集就永久被污染 —— 写完跑
   `python3 scripts/scrub-eval-from-docs.py --dry`（应报 0 处）。
3. **数字只落一处**：新读数写 `docs/实测与基线.md`，其余文档只引用它（同一条数出现两处时基线页算现状）。
4. **官网零外部资源**：`site/` 不用 CDN、不引第三方字体、不加载统计；版本号由 workflow 按 tag 注入。

## 中文是正文，英文是门面

`README.md` 与 `docs/*.md` 是事实源；`README.en.md` 与 `docs/en/` 三篇只做入口，两边的数字必须
**逐字同串**；专题文档不翻译，链回中文并注明 deep dives stay Chinese-only。

`.gitignore` 里有注释，别以为 clone 少了文件：`mnemo.db`（会话原文）、`bench/golden/*.jsonl`
（真实会话造的集）、`dist/` + `bin/`（产物，`scripts/package.sh` 重造）都不入库。`CHANGELOG.md`
只留最近三版，更早的记录在作者本机 `.backups/`（带真实语料，不随仓库发布），一览表是索引。

提 issue 请带上 `mnemo version`、`mnemo doctor` 的输出（会脱敏，但请自己扫一眼路径）与最小复现
命令；造数据用 `mnemo ingest` 灌假数据，别贴真实会话原文。