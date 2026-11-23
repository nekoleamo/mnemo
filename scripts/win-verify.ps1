# Windows 侧验证脚本（在 Windows 机器上跑这一条）
#
# 为什么要有它：双机（mac + win）是既定用法，
# 但 mnemo 的 ingest / hook / sync 这三条链路一直只在 mac 上验过。
# 没有 Windows 机器时这段代码是"写完没跑过"的，所以把它做成**一条命令、逐项打勾**，
# 谁拿到机器谁就能验，不用重新想测什么。
#
# 用法（PowerShell 5.1+，在仓库根目录）：
#   powershell -ExecutionPolicy Bypass -File scripts\win-verify.ps1
#   powershell -ExecutionPolicy Bypass -File scripts\win-verify.ps1 -SkipBuild
#
# 退出码：0 = 全部通过；1 = 有失败项（逐项打印原因）。

param(
    [switch]$SkipBuild,
    [string]$Db = "",
    [string]$Mnemo = ""
)

$ErrorActionPreference = "Continue"
$fail = 0
$pass = 0

function Step($name, [scriptblock]$body) {
    Write-Host ""
    Write-Host "== $name" -ForegroundColor Cyan
    try {
        & $body
        if ($LASTEXITCODE -ne 0) { throw "退出码 $LASTEXITCODE" }
        $script:pass++
        Write-Host "   ✓ 通过" -ForegroundColor Green
    } catch {
        $script:fail++
        Write-Host "   ✗ 失败：$_" -ForegroundColor Red
    }
}

$root = (Get-Location).Path
if (-not $Mnemo) { $Mnemo = Join-Path $root "bin\mnemo.exe" }
if (-not $Db) { $Db = Join-Path $env:USERPROFILE ".mnemo\mnemo.db" }

Write-Host "mnemo Windows 验证" -ForegroundColor Yellow
Write-Host "  仓库：$root"
Write-Host "  二进制：$Mnemo"
Write-Host "  库：$Db"
Write-Host "  PowerShell：$($PSVersionTable.PSVersion)"

# 1) 编译：Windows 上必须能编出 exe（GOOS 交叉编译不算，这里要真在本机编）
if (-not $SkipBuild) {
    Step "编译（go build）" {
        go build -o $Mnemo ./cmd/mnemo
    }
}

# 2) 版本 + schema：确认跑的是当前代码，且库能迁移到最新版
Step "版本与 schema（doctor）" {
    & $Mnemo doctor --db $Db
}

# 3) 初始化一个一次性库，验证 schema 建表路径在 win 上也通
$tmpDb = Join-Path $env:TEMP ("mnemo-win-verify-{0}.db" -f (Get-Random))
Step "初始化临时库（init --tier base）" {
    & $Mnemo init --db $tmpDb --pi-root "" --claude-root ""
}

# 4) ingest（NDJSON stdin）：跨 harness 入口，win 上的换行/编码最容易出问题
Step "ingest --stdin（UTF-8 NDJSON）" {
    $payload = @(
        '{"session_id":"win-verify-1","harness":"test","project":"C:\\tmp\\demo","ts":"2026-11-24T10:00:00Z","role":"user","text":"Windows 侧 ingest 验证：这是一条中文事件"}',
        '{"session_id":"win-verify-1","harness":"test","project":"C:\\tmp\\demo","ts":"2026-11-24T10:00:01Z","role":"assistant","text":"收到，中文与路径 C:\\tmp\\demo\\a.txt 都应正常入库"}'
    ) -join "`n"
    # 关键：用 UTF-8 无 BOM 写管道，PowerShell 默认编码会让中文变乱码
    $tmp = Join-Path $env:TEMP "mnemo-win-ingest.jsonl"
    [System.IO.File]::WriteAllText($tmp, $payload, (New-Object System.Text.UTF8Encoding($false)))
    Get-Content -Raw -Encoding UTF8 $tmp | & $Mnemo ingest --stdin --db $tmpDb --source test
    if ($LASTEXITCODE -ne 0) { throw "ingest 退出码 $LASTEXITCODE" }
}

# 5) 召回：中文两字查询（这是 mac 上踩过最多次的路径：bigram + FTS）
Step "召回中文（recall）" {
    & $Mnemo recall --db $tmpDb "中文事件" --json | Out-Null
    $out = & $Mnemo recall --db $tmpDb "中文事件" 2>&1 | Out-String
    if ($out -notmatch "ingest|中文") { throw "召回结果里没有刚才写进去的内容：$out" }
}

# 6) 同步（跨机器结论层）：导出→导入到另一个临时库，必须幂等
$tmpDb2 = Join-Path $env:TEMP ("mnemo-win-verify2-{0}.db" -f (Get-Random))
$exportFile = Join-Path $env:TEMP "mnemo-win-sync.jsonl"
Step "sync export/import（幂等）" {
    & $Mnemo sync export --db $Db -o $exportFile 2>$null
    if (-not (Test-Path $exportFile)) { throw "导出文件没生成" }
    & $Mnemo init --db $tmpDb2 --pi-root "" --claude-root "" | Out-Null
    & $Mnemo sync import --db $tmpDb2 -i $exportFile | Out-Null
    $second = & $Mnemo sync import --db $tmpDb2 -i $exportFile 2>&1 | Out-String
    if ($second -notmatch "笔记：新增 0") { throw "第二次导入不是幂等：$second" }
}

# 7) hook 自测（bash 版在 win 上靠 Git Bash；没有就跳过而不是失败）
Step "hooks selftest（需要 Git Bash；缺失则跳过）" {
    $bash = Get-Command bash -ErrorAction SilentlyContinue
    if (-not $bash) { Write-Host "   （没有 bash，跳过 —— hook 脚本在 Windows 上建议在 WSL/Git Bash 里用）"; return }
    & $bash.Source "$root/scripts/hooks/selftest.sh"
}

# 8) 定时任务（AGENTS 里的约定：win 侧自启走 local/win-schedule-tasks.ps1）
Step "计划任务（可选，缺脚本则跳过）" {
    $ps1 = Join-Path $env:USERPROFILE ".pi\agent\local\win-schedule-tasks.ps1"
    if (-not (Test-Path $ps1)) { Write-Host "   （没有 $ps1，跳过）"; return }
    & powershell -ExecutionPolicy Bypass -File $ps1 -Status
}

Remove-Item -Force $tmpDb, $tmpDb2, $exportFile -ErrorAction SilentlyContinue

Write-Host ""
if ($fail -eq 0) {
    Write-Host "全部通过（$pass 项）" -ForegroundColor Green
    exit 0
}
Write-Host "有 $fail 项失败（通过 $pass 项）" -ForegroundColor Red
Write-Host "把上面的输出贴回会话里，逐项修" -ForegroundColor Yellow
exit 1
