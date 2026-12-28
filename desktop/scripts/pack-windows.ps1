<#
.SYNOPSIS
Builds a reproducible self-contained Windows x64 portable bundle (.zip + SHA256SUMS)
for doro Desktop, embedding assets/brand/doro.ico into doro Desktop.exe.

.EXAMPLE
pwsh -File desktop/scripts/pack-windows.ps1 -OutDir H:\Temp\doro-377\dist
#>
[CmdletBinding()]
param(
    [string]$OutDir = "",
    [string]$MyGoPath = "",
    [string]$Version = "0.1.0-dev",
    [switch]$SkipZip
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$desktopDir = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot "..")).Path
$repoRoot   = (Resolve-Path -LiteralPath (Join-Path $desktopDir "..")).Path

if ([string]::IsNullOrWhiteSpace($OutDir)) {
    $OutDir = Join-Path $repoRoot "dist\desktop-portable"
}
$OutDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutDir)

# Validate MyGo CLI before mutating any output directory.
$resolvedMyGo = ""
if (-not [string]::IsNullOrWhiteSpace($MyGoPath)) {
    $candidate = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($MyGoPath)
    if (-not (Test-Path -LiteralPath $candidate -PathType Leaf)) {
        throw "Specified -MyGoPath does not exist: $MyGoPath"
    }
    $resolvedMyGo = (Resolve-Path -LiteralPath $candidate).Path
} else {
    $cmd = Get-Command mygo -ErrorAction SilentlyContinue
    if ($null -ne $cmd) {
        $resolvedMyGo = $cmd.Source
    }
}

$commitFull = (& git -C $repoRoot rev-parse HEAD 2>$null | Select-Object -First 1)
if ([string]::IsNullOrWhiteSpace($commitFull)) { $commitFull = "unknown" }
$commitShort = $commitFull.Substring(0, [Math]::Min(10, $commitFull.Length))

$goVer = (& go version | Select-Object -First 1).Trim()
$goModLines = Get-Content -LiteralPath (Join-Path $desktopDir "go.mod")
$mygoMatch = ($goModLines | Select-String -Pattern 'github\.com/egoist/mygo\s+(\S+)').Matches | Select-Object -First 1
$ccMatch   = ($goModLines | Select-String -Pattern 'github\.com/ELY-Open-Source/CrychicUI\s+(\S+)').Matches | Select-Object -First 1
$mygoVer = if ($null -ne $mygoMatch) { $mygoMatch.Groups[1].Value } else { "" }
$ccVer   = if ($null -ne $ccMatch) { $ccMatch.Groups[1].Value } else { "unknown" }

if ($resolvedMyGo -eq "" -and [string]::IsNullOrWhiteSpace($mygoVer)) {
    throw "Unable to determine pinned MyGo version from desktop/go.mod and no -MyGoPath/mygo CLI found"
}

$bundleName = "doro-desktop-windows-amd64-$commitShort"
$stageRoot  = Join-Path $OutDir "_stage-$commitShort"
$mygoOut    = Join-Path $stageRoot "mygo-bin"
$bundleDir  = Join-Path $OutDir $bundleName
$zipPath    = Join-Path $OutDir "$bundleName.zip"
$zipSumPath = "$zipPath.sha256"

if (Test-Path -LiteralPath $stageRoot) { Remove-Item -LiteralPath $stageRoot -Recurse -Force }
New-Item -ItemType Directory -Force -Path $mygoOut | Out-Null

try {
    Push-Location -LiteralPath $desktopDir
    try {
        if ($resolvedMyGo -ne "") {
            Write-Host "Building doro Desktop.exe via MyGo CLI ($resolvedMyGo)..."
            & $resolvedMyGo build -platform windows/amd64 -skip-installer -version $Version -o $mygoOut .
            if ($LASTEXITCODE -ne 0) { throw "mygo build failed with exit code $LASTEXITCODE" }
        } else {
            $mygoPkg = "github.com/egoist/mygo/cmd/mygo@$mygoVer"
            Write-Host "Building doro Desktop.exe via pinned go run $mygoPkg..."
            & go run $mygoPkg build -platform windows/amd64 -skip-installer -version $Version -o $mygoOut .
            if ($LASTEXITCODE -ne 0) { throw "go run $mygoPkg build failed with exit code $LASTEXITCODE" }
        }
    } finally {
        Pop-Location
    }

    $builtExe = Get-ChildItem -LiteralPath $mygoOut -Recurse -File | Where-Object { $_.Name -eq "doro Desktop.exe" } | Select-Object -First 1
    if ($null -eq $builtExe) {
        $builtExe = Get-ChildItem -LiteralPath $mygoOut -Recurse -File | Where-Object { $_.Extension -eq ".exe" } | Select-Object -First 1
    }
    if ($null -eq $builtExe) {
        throw "No executable produced under $mygoOut"
    }

    if (Test-Path -LiteralPath $bundleDir) { Remove-Item -LiteralPath $bundleDir -Recurse -Force }
    New-Item -ItemType Directory -Force -Path $bundleDir, (Join-Path $bundleDir "desktop") | Out-Null

    $targetExe = Join-Path $bundleDir "doro Desktop.exe"
    Copy-Item -LiteralPath $builtExe.FullName -Destination $targetExe -Force
    Copy-Item -LiteralPath (Join-Path $repoRoot "assets\brand\doro.ico") -Destination (Join-Path $bundleDir "doro.ico") -Force
    Copy-Item -LiteralPath (Join-Path $repoRoot "CLI.md") -Destination (Join-Path $bundleDir "CLI.md") -Force
    Copy-Item -LiteralPath (Join-Path $repoRoot "LICENSE") -Destination (Join-Path $bundleDir "LICENSE") -Force
    Copy-Item -LiteralPath (Join-Path $desktopDir "README.md") -Destination (Join-Path $bundleDir "desktop\README.md") -Force
    Copy-Item -LiteralPath (Join-Path $desktopDir "NOTICES.md") -Destination (Join-Path $bundleDir "desktop\NOTICES.md") -Force

    $buildTxt = @"
doro Desktop · Windows x64 · portable ($Version)
Source commit $commitFull
https://github.com/klarkxy/doro/commit/$commitFull
$goVer
MyGo $mygoVer · CrychicUI $ccVer
Build target windows/amd64, native UI (MyGo + CrychicUI), embedded doro.ico, no installer, unsigned.
"@
    [System.IO.File]::WriteAllText((Join-Path $bundleDir "BUILD.txt"), $buildTxt, [System.Text.UTF8Encoding]::new($false))

    $quickStart = @"
doro Desktop    Windows x64    便携预览版 ($Version)

将压缩包解压到新目录，直接运行 doro Desktop.exe。首次启动若尚无已保存的工作区状态，会在当前工作目录创建默认项目；已有工作区状态时将恢复上次打开的项目与窗口，可在左侧栏点击「添加项目」切换或新增目录。每个窗口拥有独立的 JS 环境、输入历史和草稿；没有固定底部输入框，活动提示符始终紧跟最后一次输出。

第一次使用
1. 未配置模型时直接进入 JS。输入 const 基数 = 40 并回车，下一轮输入 基数 + 2。
2. 输入 session.st 后按 Tab 补全，Ctrl+J 打开「变量与结果」。点击编号或变量只会插入草稿。
3. 复制 sample.js 的全部内容到 JS 提示符，按 Ctrl+Enter。点击图表数据点，使用「查看数据」切到可排序表格并复制 Markdown。
4. 若配置了模型，按 Ctrl+/ 切换到 AI 模式，可与当前窗口的 JS 变量直接协作、查看折叠执行轨迹、使用 Ctrl+E 定位失败步骤，或通过右侧「预览」「插件」面板浏览当前工作区。

使用须知
- 启动时沿用 doro 的现有用户配置；本包不含密钥、已保存会话、自启动项或云端账号。
- 详细功能、升级与回退步骤见 desktop/README.md，模型配置见 CLI.md。原生视图 v0.1 不启用 WebView。
- 升级：关闭运行中的 doro Desktop.exe，将新版解压到新目录启动。回退：关闭新版后运行旧目录程序即可（用户配置与 layout.json 不会被删除）。
"@
    [System.IO.File]::WriteAllText((Join-Path $bundleDir "快速开始.txt"), $quickStart, [System.Text.UTF8Encoding]::new($false))

    $sampleJS = @"
// 将整段复制到 doro 的 JS 提示符，按 Ctrl+Enter。
// 数据、图表和后续分析共用当前窗口。
const days = ["周一", "周二", "周三", "周四", "周五"];
const visits = [12, 19, 15, 30, 24];
const total = visits.reduce((sum, value) => sum + value, 0);
({
  deepui: {
    title: "本周访问量",
    view: {
      type: "stack",
      children: [
        { type: "row", children: [
          { type: "metric", label: "总访问", value: total, unit: "次" },
          { type: "metric", label: "日均访问", value: total / days.length, unit: "次" }
        ]},
        { type: "chart", kind: "line", label: "工作日访问量",
          categories: days, series: [{ name: "访问", values: visits }], unit: "次" }
      ]
    }
  }
})
"@
    [System.IO.File]::WriteAllText((Join-Path $bundleDir "sample.js"), $sampleJS, [System.Text.UTF8Encoding]::new($false))

    # Generate SHA256SUMS inside bundle (sorted by relative POSIX path).
    $files = Get-ChildItem -LiteralPath $bundleDir -Recurse -File | Where-Object { $_.Name -ne "SHA256SUMS" } | Sort-Object FullName
    $sumLines = New-Object System.Collections.Generic.List[string]
    foreach ($f in $files) {
        $rel = [System.IO.Path]::GetRelativePath($bundleDir, $f.FullName).Replace('\', '/')
        $hash = (Get-FileHash -LiteralPath $f.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
        $sumLines.Add("$hash  $rel")
    }
    [System.IO.File]::WriteAllText((Join-Path $bundleDir "SHA256SUMS"), (($sumLines -join "`n") + "`n"), [System.Text.UTF8Encoding]::new($false))

    if (Test-Path -LiteralPath $zipPath) { Remove-Item -LiteralPath $zipPath -Force }
    if (Test-Path -LiteralPath $zipSumPath) { Remove-Item -LiteralPath $zipSumPath -Force }

    if (-not $SkipZip) {
        Compress-Archive -LiteralPath $bundleDir -DestinationPath $zipPath -CompressionLevel Optimal
        $zipHash = (Get-FileHash -LiteralPath $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
        [System.IO.File]::WriteAllText($zipSumPath, "$zipHash  $bundleName.zip`n", [System.Text.UTF8Encoding]::new($false))
        Write-Host "Packaged portable archive: $zipPath"
        Write-Host "Archive SHA256: $zipHash"
    } else {
        Write-Host "Packaged portable directory: $bundleDir"
    }
} finally {
    if (Test-Path -LiteralPath $stageRoot) { Remove-Item -LiteralPath $stageRoot -Recurse -Force }
}
