# 分发渠道

三句话：**产物由 `scripts/package.sh` 打，清单由 `scripts/gen-packaging.sh` 渲染，仓里只放模板。**

| 渠道 | 用户敲什么 | 产物 | 状态 |
|---|---|---|---|
| 脚本（curl） | `curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh \| sh` | `scripts/install.sh` | ✅ 随仓库走 |
| 脚本（iwr） | `iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 \| iex` | `scripts/install.ps1` | ✅ 随仓库走 |
| 手动 | 下 tar.gz（Windows 另有 zip）+ `SHA256SUMS` 自验 | release 资产 | ✅ |
| Homebrew | `brew install nekoleamo/mnemo/mnemo` | `homebrew/mnemo.rb.tmpl` | ✅ `homebrew-mnemo` |
| Scoop | `scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo` + `scoop install mnemo` | `scoop/mnemo.json.tmpl` | ✅ `scoop-mnemo` |

## 为什么模板里要占位

`@@VERSION@@` / `@@SHA_*@@` 必须用**真实产物**的 sha256 填 —— 手写或抄上一版都会让安装端
校验失败（brew 更直接：`sha256 mismatch` 装不上）。所以流程固定为：

```bash
bash scripts/package.sh v0.1.0          # 出产物 + SHA256SUMS（大小超 20 MB 会 fail）
bash scripts/gen-packaging.sh v0.1.0    # 渲染到 dist/v0.1.0/packaging/
```

CI 在打 tag 时跑同样两步，并把 `mnemo.rb` / `mnemo.json` 挂进 release 资产 ——
这样"发布产物"和"分发清单"永远是同一批字节，不会出现公式里的 hash 对应不上资产的情况。

**所以本地这一步只是"预览 + 自检"**（看模板对不对、JSON 能不能解析）：`scripts/ldflags.sh`
把 builtAt 打进二进制，本地产物与 CI 产物的 sha256 必然不同，本地渲染的 `mnemo.rb` /
`mnemo.json` 里的哈希**对应不到托管的 tar.gz**。往 tap / bucket 里提交的必须是 release 资产里那份：

```bash
gh release download <tag> --pattern 'mnemo.rb' --pattern 'mnemo.json' --repo <owner>/<repo>
```

## 上线一个渠道还要做什么

- **Homebrew tap**（已上线并实测）：`nekoleamo/homebrew-mnemo` 仓，`Formula/mnemo.rb` 放**从 release 资产下载的那份**
  （见上一节，别拷本地渲染的）；
  用户 `brew install nekoleamo/mnemo/mnemo`（Homebrew 会把 `homebrew-` 前缀去掉，所以 tap 名是
  `nekoleamo/mnemo`）。**上线前必跑** `brew install` + `brew test`：Homebrew 解包会剥掉单层顶层
  目录（公式里 `Dir["*/mnemo"]` 实测取到 nil），只看模板看不出来 —— 2026-12-09 就这么踩过一次。要进 `homebrew-core` 另有门槛（star 数、无"下载二进制"硬依赖），晚点再说。
- **Scoop bucket**（已上线）：`nekoleamo/scoop-mnemo` 仓，`bucket/mnemo.json` 放**从 release 资产下载的那份**；
  用户 `scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo` + `scoop install mnemo`。
  清单里的 `checkver` / `autoupdate` 按 GitHub release 写好，后续升级 `scoop update mnemo` 即可。

## 平台矩阵

`darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`、`windows/amd64`。
没有 386 / armv6：`modernc.org/sqlite` 在这些平台上没有经过验证的构建，宁可不发。

## 安装脚本的边界

- 只做三件事：认平台、下产物、**校验 SHA256** 后装进 PATH。不碰库、不改 MCP 配置（那是 `mnemo setup`）。
- 不内置镜像地址，但留了 `MNEMO_BASE`（GitHub 不可达时指向自己的镜像/内网目录即可）。
- `iwr ... | iex` 是执行远端内容，所以校验不是可选项：`SHA256SUMS` 对不上就直接退出。

## 内网 / 镜像怎么用

仓库已公开（2026-12-09）：`raw.githubusercontent.com`、`api.github.com` 与 release 资产匿名都可用，
所以 README 里那两条 `curl | sh` / `iwr | iex` 对任何人都是通的（版本号也走匿名 API）。
内网或 GitHub 不稳时三条路：

**A. 镜像（推荐给团队 / CI）**：把 `dist/<版本>/` 整个目录（tar.gz + zip + SHA256SUMS）放到任意
静态 HTTP 后面，用 `MNEMO_BASE` 指过去 —— 脚本其余逻辑（校验、安装路径、版本号）一字不改：

```bash
MNEMO_BASE=https://mirror.example.com/mnemo/v0.5.4 sh install.sh --version v0.5.4
```

**B. 手动**：从 Releases 下产物 + `SHA256SUMS`，`shasum -a 256 -c SHA256SUMS` 通过后再取二进制
（`SHA256SUMS` 覆盖五平台 tar.gz、Windows zip 与两个安装脚本 —— 安装脚本也是要执行的东西，同样可校验）。

**C. Homebrew / Scoop**：`brew install nekoleamo/mnemo/mnemo`、
`scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo` + `scoop install mnemo`
—— 它们同样只是替你下产物并校验 sha256；镜像场景改 formula / manifest 里的 url 即可。

## Gitee 镜像（2026-12-09 上线）

GitHub 仍是**唯一事实源**；Gitee 是**同字节**的另一份（附件从 GitHub Release 下下来原样上传，
所以 sha256 两边通用，`SHA256SUMS` 一份管两边）。三个镜像仓：

| 用途 | 仓 | 用户命令 |
|---|---|---|
| 代码 + Release 附件 | `gitee.com/null_593_5354/mnemo` | `curl -fsSL https://gitee.com/null_593_5354/mnemo/raw/main/scripts/install.sh \| sh -s -- --mirror gitee` |
| Homebrew tap | `gitee.com/null_593_5354/homebrew-mnemo` | `brew tap null_593_5354/mnemo <上面的 url>` 然后 `brew install null_593_5354/mnemo/mnemo` |
| Scoop bucket | `gitee.com/null_593_5354/scoop-mnemo` | `scoop bucket add mnemo <上面的 url>` 然后 `scoop install mnemo` |

**两条纪律，违反任一条都会让 brew/scoop 校验失败：**

1. **gitee 仓里的清单必须由 `scripts/gen-packaging.sh --mirror gitee` 渲染，不要手改。**
   它只把下载地址与 homepage 换到 Gitee，`sha256`/`hash` 逐字不变；`--mirror gitee` 自检会把
   清单里的每个哈希逐个对回 `SHA256SUMS`（换源换错了就报错退出）。
2. **渲染的输入必须是当次 Release 的 `SHA256SUMS`，不是本地 `dist/`。**
   `ldflags.sh` 把 `builtAt` 打进二进制 —— 本地重打与 CI 产物的哈希必然不同。2026-12-09 实测踩过：
   拿本地 dist 渲染，`brew fetch` 直接报 "reports different checksum"。正确形状：

```bash
gh release download <tag> --pattern 'SHA256SUMS' --dir rel
bash scripts/gen-packaging.sh <tag> --dir rel --mirror gitee   # 出 rel/packaging-gitee/
```

CI 的 `release.yml` 已经这么做了（`mirror-repos` job）：取本次 Release 资产 → 渲染 → 提交到
两个 gitee 清单仓；**GitHub 那两份始终指向 GitHub**，不动。
