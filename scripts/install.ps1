<#
.SYNOPSIS
  mnemo 安装脚本（Windows）：下载发布产物 → 校验 SHA256 → 解到 PATH。

.DESCRIPTION
  用一条命令装：
    iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 | iex

  装到哪：默认 $env:LOCALAPPDATA\mnemo\bin（不需要管理员），并把它加进**当前用户**的 PATH。
  安装包是 .tar.gz：Windows 10 1803+ 自带 tar.exe，用它解开（不额外拉 7zip）。
  为什么要校验 SHA256：脚本是 `| iex` 执行远端内容的形态，产物必须能对上 release 里的
  SHA256SUMS，否则"下载链路被换掉"这件事没人能发现。

.PARAMETER Version
  装指定版本（vX.Y.Z）。默认取 GitHub 上的 latest。

.PARAMETER Prefix
  装到哪个目录。默认 $env:LOCALAPPDATA\mnemo\bin。

.PARAMETER Repo
  换仓库（fork 用）。默认 nekoleamo/mnemo。

.PARAMETER Mirror
  github（默认）或 gitee。Gitee 是**同字节镜像**：GitHub 仍是事实源，哈希两边通用。
  这条是显式开关，不做自动切换 —— 自动切换会让人不知道自己在信哪一台。

.PARAMETER NoPath
  不修改用户 PATH（只装文件）。

.EXAMPLE
  iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 | iex

.EXAMPLE
  # 装指定版本到自定目录
  & ([scriptblock]::Create((iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1).Content)) -Version v0.1.0 -Prefix D:\bin

.EXAMPLE
  # 走 Gitee 镜像（国内直连快）
  iwr -useb https://gitee.com/null_593_5354/mnemo/raw/main/scripts/install.ps1 | iex
  # 或者：$env:MNEMO_MIRROR='gitee'; iwr -useb https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1 | iex
#>
[CmdletBinding()]
param(
  [string]$Version = $env:MNEMO_VERSION,
  [string]$Prefix = $env:MNEMO_PREFIX,
  [string]$Repo = $(if ($env:MNEMO_REPO) { $env:MNEMO_REPO } else { 'nekoleamo/mnemo' }),
  [string]$Mirror = $(if ($env:MNEMO_MIRROR) { $env:MNEMO_MIRROR } else { 'github' }),
  [string]$GiteeRepo = $(if ($env:MNEMO_GITEE_REPO) { $env:MNEMO_GITEE_REPO } else { 'null_593_5354/mnemo' }),
  [switch]$NoPath
)

$ErrorActionPreference = 'Stop'

# Windows PowerShell 5.1 默认可能还在 TLS 1.0/1.1，GitHub 只收 1.2+
if ($PSVersionTable.PSVersion.Major -lt 6) {
  [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
}

function Fail([string]$msg) {
  Write-Host "✗ $msg" -ForegroundColor Red
  exit 1
}

# ---- 平台 ---------------------------------------------------------------
$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  'x86' { Fail '不支持 32 位 Windows（发布产物只有 amd64 / arm64）' }
  default {
    if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq 'Arm64') { 'arm64' } else { 'amd64' }
  }
}

$tarExe = Join-Path $env:SystemRoot 'System32\tar.exe'
if (-not (Test-Path $tarExe)) { Fail '找不到 tar.exe（需要 Windows 10 1803+）' }

# ---- 镜像档 -------------------------------------------------------------
if ($Mirror -notin @('github', 'gitee')) { Fail "Mirror 只认 github / gitee（拿到 '$Mirror'）" }
$giteeSite = "https://gitee.com/$GiteeRepo"

# ---- 版本 ---------------------------------------------------------------
if (-not $Version -and $Mirror -eq 'gitee') {
  # Gitee API v5 匿名可读；404 时退回 302 的 Location（Gitee 不接受 HEAD，所以用 GET 读头）。
  try {
    $rel = Invoke-RestMethod -UseBasicParsing -Uri "https://gitee.com/api/v5/repos/$GiteeRepo/releases/latest" `
      -Headers @{ 'User-Agent' = 'mnemo-install' }
    $Version = $rel.tag_name
  } catch {
    try {
      $resp = Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri "$giteeSite/releases/latest" -ErrorAction SilentlyContinue
      $loc = $resp.Headers['Location']
      if ($loc -match '/tag/(v[^/]+)$') { $Version = $Matches[1] }
    } catch { }
  }
}
if (-not $Version -and $Mirror -eq 'github') {
  try {
    $rel = Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$Repo/releases/latest" `
      -Headers @{ 'User-Agent' = 'mnemo-install' }
    $Version = $rel.tag_name
  } catch {
    # API 限流（60 次/小时/IP）时退回重定向地址，不花配额
    try {
      $resp = Invoke-WebRequest -UseBasicParsing -Method Head -MaximumRedirection 5 -Uri "https://github.com/$Repo/releases/latest"
      $uri = $resp.BaseResponse.RequestMessage.RequestUri
      if (-not $uri) { $uri = $resp.BaseResponse.ResponseUri }   # PS 5.1 的形状
      if ($uri) { $Version = ($uri.AbsoluteUri -split '/')[-1] }
    } catch { }
  }
}
if ($Version -notmatch '^v\d') {
  if ($Mirror -eq 'gitee') {
    Write-Host "✗ 取不到 Gitee 上的 latest 版本（$GiteeRepo）：Gitee 不可达，或镜像还没建。" -ForegroundColor Red
    Write-Host "  · 指定版本：… | iex -Version vX.Y.Z（或 `$env:MNEMO_VERSION='vX.Y.Z'）"
    Write-Host "  · 回退到 GitHub（事实源）：iwr -useb https://raw.githubusercontent.com/$Repo/main/scripts/install.ps1 | iex"
  } else {
    Write-Host "✗ 取不到 latest 版本（得到 '$Version'）。用 -Version vX.Y.Z 指定" -ForegroundColor Red
  }
  exit 1
}

$name = "mnemo_${Version}_windows_${arch}"
# MNEMO_BASE 最优先（镜像/内网）；否则按 -Mirror 选主机。两边的直链同形（同 tag、同文件名）。
$base = if ($env:MNEMO_BASE) {
  $env:MNEMO_BASE
} elseif ($Mirror -eq 'gitee') {
  "$giteeSite/releases/download/$Version"
} else {
  "https://github.com/$Repo/releases/download/$Version"
}
$tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("mnemo-install-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp | Out-Null

try {
  # ---- 下载 + 校验 ------------------------------------------------------
  Write-Host "→ 下载 $name.tar.gz（$Version，来源 $Mirror）"
  $pkg = Join-Path $tmp "$name.tar.gz"
  try {
    Invoke-WebRequest -UseBasicParsing -Uri "$base/$name.tar.gz" -OutFile $pkg
    Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS" -OutFile (Join-Path $tmp 'SHA256SUMS')
  } catch {
    Write-Host "✗ 下载失败：$base/$name.tar.gz" -ForegroundColor Red
    if ($Mirror -eq 'gitee') {
      # 镜像不可达不静默回退：用户选了镜像，就得知道这次没走成、以及怎么走 GitHub。
      Write-Host "  Gitee 镜像不可达。GitHub 是事实源、字节一致，可以改用："
      Write-Host "    iwr -useb https://raw.githubusercontent.com/$Repo/main/scripts/install.ps1 | iex"
    }
    exit 1
  }

  $want = (Get-Content (Join-Path $tmp 'SHA256SUMS') |
    Where-Object { $_ -match "\s(\./)?$([regex]::Escape($name)).tar\.gz$" } |
    ForEach-Object { ($_ -split '\s+')[0] } | Select-Object -First 1)
  if (-not $want) { Fail "SHA256SUMS 里没有 $name.tar.gz（版本可能没有这个平台的产物）" }
  $got = (Get-FileHash -Algorithm SHA256 -Path $pkg).Hash.ToLower()
  if ($got -ne $want.ToLower()) { Fail "校验失败：期望 $want，实际 $got（产物被篡改或下载不完整）" }

  & $tarExe -xzf $pkg -C $tmp
  if ($LASTEXITCODE -ne 0) { Fail '解压失败' }

  # ---- 装 --------------------------------------------------------------
  if (-not $Prefix) { $Prefix = Join-Path $env:LOCALAPPDATA 'mnemo\bin' }
  New-Item -ItemType Directory -Force -Path $Prefix | Out-Null
  $dst = Join-Path $Prefix 'mnemo.exe'
  Copy-Item -Force (Join-Path $tmp "$name\mnemo.exe") $dst

  $ver = (& $dst version 2>$null | Select-Object -First 1)
  Write-Host "✓ 已安装 $ver → $dst" -ForegroundColor Green

  # ---- PATH -----------------------------------------------------------
  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  $parts = @($userPath -split ';' | Where-Object { $_ })
  if ($NoPath) {
    Write-Host "· 跳过 PATH 修改（-NoPath）；手动加：$Prefix" -ForegroundColor Yellow
  } elseif ($parts -notcontains $Prefix) {
    [Environment]::SetEnvironmentVariable('Path', (($parts + $Prefix) -join ';'), 'User')
    $env:Path = "$env:Path;$Prefix"
    Write-Host "· 已把 $Prefix 加进用户 PATH（新开的终端才生效）"
  }

  Write-Host @"

下一步（新开一个终端）：
  mnemo setup                 # 探测采集源 → 首索引 → 写 MCP 配置 → 体检
  mnemo recall "以前问过的那个问题"
  mnemo doctor                # 体检（全绿 exit 0）
"@
} finally {
  Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
