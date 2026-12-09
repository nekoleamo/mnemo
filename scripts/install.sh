#!/bin/sh
# mnemo 安装脚本（macOS / Linux）：下载发布产物 → 校验 SHA256 → 装到 PATH。
#
#   curl -fsSL https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh | sh
#
# 可选参数（也可以走环境变量）：
#   --version <vX.Y.Z>   装指定版本（默认 GitHub 上的 latest）
#   --prefix  <目录>     装到哪（默认 /usr/local/bin 可写就用它，否则 ~/.local/bin）
#   --repo    <a/b>      换仓库（fork 用）
#   --from    <目录>     从本地 dist/vX.Y.Z 目录装（不走网络；发布前本机验一遍用）
#
# 装完会自动跑一次 `mnemo setup`：把注入钩子与各 harness 的 MCP command 指到**这个安装位**。
# 这一步不是客套 —— 2026-12-06 实测三处入口跑三个不同二进制（安装位 v0.4.4 / 仓库 dev /
# bin/mnemo），MCP 指的还是 v0.4.4，而真机每轮注入走的正是它。
#
# 为什么不用 `go install`：这个仓库的发布守门之一是"二进制 ≤20 MB"（`-tags nofips`），
# 而 `go install` 走默认 tags，装出来的产物与 release 不是同一个东西。
set -eu

REPO="${MNEMO_REPO:-nekoleamo/mnemo}"
# 镜像档：`--mirror gitee` / MNEMO_MIRROR=gitee。GitHub 始终是事实源，Gitee 只是**同字节**的另一份；
# 这是给没有代理的国内用户的一条显式命令，不是自动切换（自动切换会让人不知道自己在信哪一台）。
MIRROR="${MNEMO_MIRROR:-github}"
GITEE_REPO="${MNEMO_GITEE_REPO:-null_593_5354/mnemo}"
GITEE_SITE="https://gitee.com/${GITEE_REPO}"
VERSION="${MNEMO_VERSION:-}"
PREFIX="${MNEMO_PREFIX:-}"
FROM="${MNEMO_FROM:-}"

usage() {
	cat <<'EOF'
用法：install.sh [--version vX.Y.Z] [--prefix 目录] [--repo a/b] [--mirror gitee] [--from 目录]

  --version vX.Y.Z   装指定版本（默认 latest）
  --prefix 目录      装到哪（默认 /usr/local/bin 可写就用它，否则 ~/.local/bin）
  --repo a/b         换仓库（fork 用）
  --mirror gitee     走 Gitee 镜像（国内直连快；GitHub 仍是事实源，字节一致、哈希通用）
  --from 目录        从本地 dist/vX.Y.Z 装（不走网络；版本默认取目录名）

也可以用环境变量：MNEMO_VERSION / MNEMO_PREFIX / MNEMO_REPO / MNEMO_BASE（下载根地址）/
MNEMO_MIRROR（github|gitee）/ MNEMO_GITEE_REPO / MNEMO_FROM（同 --from）/ MNEMO_NO_SETUP=1。
EOF
	exit 0
}

while [ $# -gt 0 ]; do
	case "$1" in
	--version | -v) VERSION="${2:?--version 需要值}"; shift 2 ;;
	--prefix | -p) PREFIX="${2:?--prefix 需要值}"; shift 2 ;;
	--repo) REPO="${2:?--repo 需要值}"; shift 2 ;;
	--from) FROM="${2:?--from 需要值}"; shift 2 ;;
	--mirror) MIRROR="${2:?--mirror 需要值（github|gitee）}"; shift 2 ;;
	--help | -h) usage ;;
	*) echo "未知参数：$1（--help 看用法）" >&2; exit 2 ;;
	esac
done

# ---- 平台 ----------------------------------------------------------------
os="$(uname -s)"
case "$os" in
Darwin) os=darwin ;;
Linux) os=linux ;;
*)
	echo "✗ 不支持的平台：${os}（Windows 用 scripts/install.ps1）" >&2
	exit 1
	;;
esac

arch="$(uname -m)"
case "$arch" in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*)
	echo "✗ 不支持的 CPU 架构：${arch}（发布产物只有 amd64 / arm64）" >&2
	exit 1
	;;
esac

# ---- 工具（curl 或 wget 任一；sha256 校验也两套）--------------------------
if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL "$1" -o "$2"; }
	fetch_stdout() { curl -fsSL "$1"; }
	# 只取"最终落到的 URL"（-L 跟随重定向，不下载正文）。用途：GitHub API 被限流时
	# 用 releases/latest 的重定向地址拿 tag —— 不花配额、不解析 HTML。必须跟已选中的下载器走：
	# 只有 wget 的机器上硬编码 curl 会让这条回退静默失效（2026-12-08 审查 D3 的返工点）。
	fetch_url_effective() { curl -fsSIL -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
	fetch() { wget -q "$1" -O "$2"; }
	fetch_stdout() { wget -q -O - "$1"; }
	fetch_url_effective() { wget -q -S --max-redirect=10 --spider "$1" 2>&1 | sed -n 's/^ *Location: *//p' | tail -1; }
else
	echo "✗ 需要 curl 或 wget" >&2
	exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
	sha_check() { sha256sum -c "$1"; }
elif command -v shasum >/dev/null 2>&1; then
	sha_check() { shasum -a 256 -c "$1"; }
else
	echo "✗ 需要 sha256sum 或 shasum 来校验产物" >&2
	exit 1
fi

# ---- 本地产物模式（--from）------------------------------------------------
# 发布前在本机验一遍"装 + 重接入口"：不碰网络，sha256 校验照跑（本地也要验，否则验的是
# 另一份文件）。版本默认取目录名（dist/v0.5.3 → v0.5.3）。
if [ -n "$FROM" ]; then
	[ -d "$FROM" ] || { echo "✗ --from 目录不存在：$FROM" >&2; exit 1; }
	fetch() { cp "$1" "$2"; }
	fetch_stdout() { cat "$1"; }
	fetch_url_effective() { echo "$1"; } # 本地模式不解析重定向：给什么算什么
	if [ -z "$VERSION" ]; then
		VERSION="$(cd "$FROM" && pwd | sed 's|.*/||')"
	fi
fi

case "$MIRROR" in
github | gitee) ;;
*)
	echo "✗ --mirror 只认 github / gitee（拿到 ${MIRROR}）" >&2
	exit 2
	;;
esac

# ---- 版本 ----------------------------------------------------------------
if [ -z "$VERSION" ] && [ -z "$FROM" ] && [ "$MIRROR" = gitee ]; then
	# Gitee 的 API v5 匿名可读（实测 200，给 tag_name）；404 时退回 302 的 Location
	# —— 注意 Gitee **不接受 HEAD**（405），所以别用 fetch_url_effective 那种 -I 形态。
	VERSION="$(fetch_stdout "https://gitee.com/api/v5/repos/${GITEE_REPO}/releases/latest" 2>/dev/null |
		sed -n 's/.*"tag_name" *: *"\([^"]*\)".*/\1/p' | head -1)" || true
	if [ -z "$VERSION" ] && command -v curl >/dev/null 2>&1; then
		# 302 回退：Gitee 对 HEAD 回 405，所以只读 GET 的响应头（不下载正文）取 Location。
		loc="$(curl -fsS -o /dev/null -D - "${GITEE_SITE}/releases/latest" 2>/dev/null |
			sed -n 's/^[Ll]ocation: *//p' | tr -d '\r' | tail -1)"
		case "$loc" in */tag/v*) VERSION="${loc##*/tag/}" ;; esac
	fi
fi
if [ -z "$VERSION" ] && [ -z "$FROM" ] && [ "$MIRROR" = github ]; then
	# 先问 API（拿得到 tag_name），被限流时退回重定向地址（不花配额）
	VERSION="$(fetch_stdout "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null |
		sed -n 's/.*"tag_name" *: *"\([^"]*\)".*/\1/p' | head -1)" || true
fi
# 这条 GitHub 回退只在 github 档跑：镜像档下若允许它兜底，就会出现"选了 Gitee、
# 却悄悄从 GitHub 拿了版本号"的跨源切换 —— 用户以为自己在走国内链路，其实没有。
if [ -z "$VERSION" ] && [ -z "$FROM" ] && [ "$MIRROR" = github ]; then
	# 限流回退：**取重定向的最终 URL**，而不是抓 HTML 正文。
	# 以前抓正文首行再比 `v[0-9]*`，而 releases/latest 回的是整页 HTML，必然读不到版本
	# （2026-12-08 审查 D3：注释承诺的回退其实从未生效过）。
	VERSION="$(fetch_url_effective "https://github.com/${REPO}/releases/latest" 2>/dev/null |
		sed -e 's|[?#].*||' -e 's|.*/tag/||' -e 's|.*/||')" || true
fi
case "$VERSION" in
v[0-9]*) ;;
*)
	if [ "$MIRROR" = gitee ]; then
		echo "✗ 取不到 Gitee 上的 latest 版本（${GITEE_REPO}）。可能原因：Gitee 不可达 / 镜像还没建。" >&2
		echo "  · 指定版本：... | sh -s -- --mirror gitee --version vX.Y.Z" >&2
		echo "  · 回退到 GitHub（事实源）：curl -fsSL https://raw.githubusercontent.com/${REPO}/main/scripts/install.sh | sh" >&2
	else
		echo "✗ 取不到 latest 版本（网络或 GitHub 限流）。用 --version vX.Y.Z 指定一个试试" >&2
	fi
	exit 1
	;;
esac

name="mnemo_${VERSION}_${os}_${arch}"
# 产物下载根：MNEMO_BASE 最优先（给镜像/内网用，也方便本地验脚本）；
# 否则按 --mirror 选主机。Gitee 与 GitHub 的直链**同形**（同 tag、同文件名，只差 host 与仓库路径），
# 所以换源只换这个前缀，SHA256SUMS 里那一行两边通用。
if [ -n "${MNEMO_BASE:-}" ]; then
	base="$MNEMO_BASE"
elif [ "$MIRROR" = gitee ]; then
	base="${GITEE_SITE}/releases/download/${VERSION}"
else
	base="https://github.com/${REPO}/releases/download/${VERSION}"
fi
if [ -n "$FROM" ]; then
	base="$FROM"
fi

# ---- 下载 + 校验 ---------------------------------------------------------
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

echo "→ 下载 ${name}.tar.gz（${VERSION}，来源 ${MIRROR}）"
fetch "${base}/${name}.tar.gz" "$tmp/${name}.tar.gz" || {
	echo "✗ 下载失败：${base}/${name}.tar.gz" >&2
	if [ "$MIRROR" = gitee ]; then
		# 镜像不可达**不许静默回退**：用户选了镜像，就得知道这次没走成，以及怎么走 GitHub。
		echo "  Gitee 镜像不可达。GitHub 是事实源、字节一致，可以改用：" >&2
		echo "    curl -fsSL https://raw.githubusercontent.com/${REPO}/main/scripts/install.sh | sh" >&2
	fi
	exit 1
}
fetch "${base}/SHA256SUMS" "$tmp/SHA256SUMS" || {
	echo "✗ 下载 SHA256SUMS 失败（${base}/SHA256SUMS）" >&2
	exit 1
}
# 只挑出本产物的那一行（SHA256SUMS 里带 ./ 前缀，两种写法都认），再在 $tmp 里校验
awk -v n="${name}.tar.gz" '$2 == n || $2 == "./" n { print }' "$tmp/SHA256SUMS" >"$tmp/sum.txt"
if [ ! -s "$tmp/sum.txt" ]; then
	echo "✗ SHA256SUMS 里没有 ${name}.tar.gz（版本可能没有这个平台的产物）" >&2
	exit 1
fi
(cd "$tmp" && sha_check sum.txt) || {
	echo "✗ 校验失败，产物可能被篡改或下载不完整" >&2
	exit 1
}

tar -xzf "$tmp/${name}.tar.gz" -C "$tmp"

# ---- 装 ----------------------------------------------------------------
if [ -z "$PREFIX" ]; then
	if [ -w /usr/local/bin ]; then
		PREFIX=/usr/local/bin
	else
		PREFIX="$HOME/.local/bin"
	fi
fi
mkdir -p "$PREFIX"
cp "$tmp/${name}/mnemo" "$PREFIX/mnemo"
chmod 0755 "$PREFIX/mnemo"

echo "✓ 已安装 $("$PREFIX/mnemo" version 2>/dev/null | head -1 || echo mnemo) → $PREFIX/mnemo"
case ":$PATH:" in
*":$PREFIX:"*) ;;
*) echo "⚠ $PREFIX 不在 PATH 里，加一句：export PATH=\"$PREFIX:\$PATH\"" >&2 ;;
esac

# ---- 重接入口 ------------------------------------------------------------
# 装完必须把钩子与各 harness 的 MCP command 指到**这个安装位**：真机唯一入口是安装位，
# 否则会出现"装了新版本，注入还在跑旧二进制"（2026-12-06 实测：落后 36 个提交）。
if [ "${MNEMO_NO_SETUP:-0}" = "1" ]; then
	echo "（跳过 mnemo setup：MNEMO_NO_SETUP=1）"
else
	# 把目标二进制**显式**交给 setup：mnemo setup 默认按 PATH → ~/.local/bin 找安装位，
	# --prefix 落在这两者之后时会写进另一个（旧）二进制，而安装脚本仍然打印成功
	# （2026-12-08 审查）。MNEMO_SETUP_BIN 是 resolveInstallBin 的第一优先级。
	echo "→ mnemo setup（把注入钩子与 MCP 配置指到 $PREFIX/mnemo）"
	MNEMO_SETUP_BIN="$PREFIX/mnemo" "$PREFIX/mnemo" setup ||
		echo "⚠ setup 没跑通（安装已完成）：稍后手动跑 MNEMO_SETUP_BIN=$PREFIX/mnemo $PREFIX/mnemo setup" >&2
fi

cat <<EOF

下一步：
  mnemo setup                 # 探测采集源 → 首索引 → 写 MCP 配置 → 体检
  mnemo recall "以前问过的那个问题"
  mnemo doctor                # 体检（全绿 exit 0）
EOF
