# 分发渠道

三句话：**产物由 `scripts/package.sh` 打，清单由 `scripts/gen-packaging.sh` 渲染，仓里只放模板。**

| 渠道 | 用户敲什么 | 产物 | 状态 |
|---|---|---|---|
| 脚本（curl） | `curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh \| sh` | `scripts/install.sh` | ✅ 随仓库走 |
| 脚本（iwr） | `iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 \| iex` | `scripts/install.ps1` | ✅ 随仓库走 |
| 手动 | 下 tar.gz（Windows 另有 zip）+ `SHA256SUMS` 自验 | release 资产 | ✅ |
| Homebrew | `brew install nekoleamo/tap/mnemo` | `homebrew/mnemo.rb.tmpl` | 🚧 等 `homebrew-tap` 仓 |
| Scoop | `scoop install mnemo` | `scoop/mnemo.json.tmpl` | 🚧 等 `scoop-bucket` 仓 |

## 为什么模板里要占位

`@@VERSION@@` / `@@SHA_*@@` 必须用**真实产物**的 sha256 填 —— 手写或抄上一版都会让安装端
校验失败（brew 更直接：`sha256 mismatch` 装不上）。所以流程固定为：

```bash
bash scripts/package.sh v0.1.0          # 出产物 + SHA256SUMS（大小超 20 MB 会 fail）
bash scripts/gen-packaging.sh v0.1.0    # 渲染到 dist/v0.1.0/packaging/
```

CI 在打 tag 时跑同样两步，并把 `mnemo.rb` / `mnemo.json` 挂进 release 资产 ——
这样"发布产物"和"分发清单"永远是同一批字节，不会出现公式里的 hash 对应不上资产的情况。

## 上线一个渠道还要做什么

- **Homebrew tap**：建 `nekoleamo/homebrew-tap` 仓 → 把渲染出的 `mnemo.rb` 放进 `Formula/` →
  `brew install --build-from-source nekoleamo/tap/mnemo` 本地验一遍（公式里 `bin.install Dir["*/mnemo"].first`
  依赖产物目录名，验一次有底）。要进 `homebrew-core` 另有门槛（star 数、无"下载二进制"硬依赖），晚点再说。
- **Scoop bucket**：建 `nekoleamo/scoop-bucket` 仓 → `mnemo.json` 放 `bucket/` 下 →
  `scoop install mnemo` 验。清单里的 `checkver` / `autoupdate` 已经按 GitHub release 写好，
  桶里后续升级可以只跑 `scoop update` 检查。

## 平台矩阵

`darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`、`windows/amd64`。
没有 386 / armv6：`modernc.org/sqlite` 在这些平台上没有经过验证的构建，宁可不发。

## 安装脚本的边界

- 只做三件事：认平台、下产物、**校验 SHA256** 后装进 PATH。不碰库、不改 MCP 配置（那是 `mnemo setup`）。
- 不内置镜像地址，但留了 `MNEMO_BASE`（GitHub 不可达时指向自己的镜像/内网目录即可）。
- `iwr ... | iex` 是执行远端内容，所以校验不是可选项：`SHA256SUMS` 对不上就直接退出。

## 私有仓 / 内网怎么用（当前状态）

仓库现在是**私有**的：匿名访问 `raw.githubusercontent.com` 与 `api.github.com` 都是 404，
所以 README 里那两条 `curl | sh` / `iwr | iex` 对**非仓库成员**暂时是死的（版本号取的也是匿名 API）。
三种能用的路，按推荐顺序：

**A. 有 GitHub 权限的人：`gh release download`**（已验证，产物与 SHA256SUMS 一致）

```bash
gh release download v0.2.0 --repo nekoleamo/mnemo --pattern 'mnemo_*_darwin_arm64.tar.gz'
tar xzf mnemo_*.tar.gz && shasum -a 256 -c SHA256SUMS   # 需先下载 SHA256SUMS
mv mnemo_v0.2.0_darwin_arm64/mnemo ~/.local/bin/mnemo
```

**B. 内网镜像（脚本完整可用，推荐给团队/CI）**

把 `dist/<版本>/` 整个目录（tar.gz + zip + SHA256SUMS）放到任意静态 HTTP 后面，
再用 `MNEMO_BASE` 指过去 —— 脚本的其余逻辑（校验、安装路径、版本号）一字不改：

```bash
MNEMO_BASE=https://mirror.example.com/mnemo/v0.2.0 sh install.sh --version v0.2.0
```

同理，脚本本体的分发也只依那一句：镜像上放一份 `install.sh` 即可，不必走 GitHub。

**C. 只要脚本本体（不下载产物）**：私有仓的 raw 需要带 token

```bash
TOKEN=$(gh auth token)   # 需要 repo 权限
curl -fsSL -H "Authorization: Bearer $TOKEN" \
  https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh -o install.sh
```

注意这条只解决"拿到脚本"；脚本里后续的下载仍会 404（它不带认证头）。
**要给非成员用，只能走 B（镜像）或把仓库改成公开** —— 后者需要先扫一遍提交历史里的凭据/本机路径/真实会话 id。
