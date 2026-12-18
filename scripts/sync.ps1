<#
.SYNOPSIS
    单一源码 → 多平台(Gitee + GitHub)同步脚本。

.DESCRIPTION
    同一个库需要同时发布到 Gitee 和 GitHub，但两个平台的 module 路径必须不同：
        gitee.com/antonyzeus/zaplogmanager
        github.com/antonyzeus3623/zaplogmanager
    于是常见做法是维护两份代码、两份远程仓库 —— 极易漂移。

    本脚本的思路：**本地只维护一份源码（master 分支），用两个 remote 指向两个平台**。
        - master 分支     : go.mod 的 module 是 gitee 路径，直接推送到 gitee 远程
        - gh-master 分支  : 由 master 自动派生，go.mod 的 module 被改写成 github 路径，推送到 github 远程
    脚本负责改写 go.mod 的 module 行、提交并推送，源码本身永远只有一份需要人工维护。

.PARAMETER Push
    真正推送。缺省时只做演练（dry-run），打印将要执行的动作。

.PARAMETER Only
    只处理指定平台：all(默认) / gitee / github。

.PARAMETER Force
    允许历史重写（git push --force）。
    两个平台历史不一致时首次同步必须加此参数（会覆盖目标平台的旧提交历史）。

.PARAMETER Message
    派生分支的提交信息，默认 "chore: sync to <平台> (module path)"。

.PARAMETER Tag
    同时在两个平台打上同名版本标签，例如 v1.4.0。
    两个平台的 v1.4.0 指向各自平台的提交（module 路径不同，提交必然不同），
    本地则用 v1.4.0 / v1.4.0.github 这样的不同名字保存，推送时映射成同一个标签名。

.EXAMPLE
    .\scripts\sync.ps1                 # 演练，看看会做什么
    .\scripts\sync.ps1 -Push           # 推送到两个平台
    .\scripts\sync.ps1 -Push -Force    # 首次统一历史时使用
    .\scripts\sync.ps1 -Push -Tag v1.4.0  # 推送并给两个平台打 v1.4.0 标签
#>
[CmdletBinding()]
param(
    [switch]$Push,
    [switch]$Force,
    [ValidateSet('all', 'gitee', 'github')]
    [string]$Only = 'all',
    [string]$Message,
    [string]$Tag
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot = Split-Path -Parent $ScriptDir
$ConfigFile = Join-Path $ScriptDir 'sync.config.json'

# ---------------------------------------------------------------- 工具函数

function Write-Step([string]$Text) {
    Write-Host "==> $Text" -ForegroundColor Cyan
}

function Write-Info([string]$Text) {
    Write-Host "    $Text"
}

function Write-Warn([string]$Text) {
    Write-Host "    ! $Text" -ForegroundColor Yellow
}

function Write-Err([string]$Text) {
    Write-Host "    x $Text" -ForegroundColor Red
}

function Invoke-Git {
    param(
        [Parameter(Mandatory)][string[]]$Arguments,
        [switch]$AllowFailure
    )
    $output = & git -C $RepoRoot @Arguments 2>&1
    $code = $LASTEXITCODE
    if ($code -ne 0 -and -not $AllowFailure) {
        throw "git $($Arguments -join ' ') 执行失败(exit $code):`n$($output -join "`n")"
    }
    return [pscustomobject]@{
        ExitCode = $code
        Output   = ($output | Out-String).Trim()
    }
}

# 改写 go.mod 的 module 行，其余内容（含换行符）保持原样
function Set-GoModulePath {
    param([Parameter(Mandatory)][string]$ModulePath)

    $goMod = Join-Path $RepoRoot 'go.mod'
    if (-not (Test-Path -LiteralPath $goMod)) {
        throw "找不到 go.mod：$goMod"
    }

    $text = [System.IO.File]::ReadAllText($goMod)
    $new  = [regex]::Replace($text, '(?m)^module\s+\S+', "module $ModulePath")
    if ($new -eq $text) {
        return $false
    }
    # UTF-8 无 BOM，避免引入 BOM 造成 go.mod 解析异常
    [System.IO.File]::WriteAllText($goMod, $new, (New-Object System.Text.UTF8Encoding($false)))
    return $true
}

function Get-GoModulePath {
    $goMod = Join-Path $RepoRoot 'go.mod'
    $text = [System.IO.File]::ReadAllText($goMod)
    $m = [regex]::Match($text, '(?m)^module\s+(\S+)')
    if (-not $m.Success) {
        throw "无法解析 go.mod 的 module 声明"
    }
    return $m.Groups[1].Value
}

# ---------------------------------------------------------------- 主流程

if (-not (Test-Path -LiteralPath $ConfigFile)) {
    throw "缺少配置文件：$ConfigFile"
}
$cfg = Get-Content -LiteralPath $ConfigFile -Raw -Encoding UTF8 | ConvertFrom-Json

Write-Step "仓库：$RepoRoot"
Invoke-Git -Arguments @('rev-parse', '--git-dir') | Out-Null

# 1) 工作区必须干净
$status = (Invoke-Git -Arguments @('status', '--porcelain')).Output
if ($status.Trim()) {
    Write-Err "工作区有未提交改动，请先提交或 stash 后再执行同步："
    Write-Host $status
    exit 1
}

# 2) 当前必须位于 canonical 分支（源码只在这里手工维护）
$currentBranch = (Invoke-Git -Arguments @('rev-parse', '--abbrev-ref', 'HEAD')).Output
if ($currentBranch -ne $cfg.canonicalBranch) {
    Write-Err "当前分支是 '$currentBranch'，请先切换到 '$($cfg.canonicalBranch)' 再执行同步。"
    exit 1
}

# 3) 远程必须都已配置
$remotes = (Invoke-Git -Arguments @('remote')).Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ }
foreach ($t in $cfg.targets) {
    if ($remotes -notcontains $t.remote) {
        Write-Err "缺少远程仓库 '$($t.remote)'，请先执行： git remote add $($t.remote) <url>"
        exit 1
    }
}

$targets = @($cfg.targets) | Where-Object { $Only -eq 'all' -or $_.name -eq $Only }
if (-not $targets) {
    Write-Err "没有匹配的平台：$Only"
    exit 1
}

Write-Step "canonical 分支：$($cfg.canonicalBranch)  module：$($cfg.canonicalModule)"
foreach ($t in $targets) {
    Write-Info "目标平台 $($t.name) -> remote=$($t.remote) branch=$($t.remoteBranch) module=$($t.module)"
}
if (-not $Push) {
    Write-Warn "演练模式（未加 -Push），不会真正推送。"
}

$canonicalModule = Get-GoModulePath
if ($canonicalModule -ne $cfg.canonicalModule) {
    Write-Err "go.mod 的 module ($canonicalModule) 与配置的 canonicalModule ($($cfg.canonicalModule)) 不一致，请先修正。"
    exit 1
}

# 4) 逐个平台同步
foreach ($t in $targets) {
    Write-Step "同步到 $($t.name)"

    # 该平台对应的提交（打标签时要用）
    $targetCommit = (Invoke-Git -Arguments @('rev-parse', $cfg.canonicalBranch)).Output

    if ($t.localBranch -eq $cfg.canonicalBranch) {
        # canonical 分支本身：module 天然正确，直接推
        if ((Get-GoModulePath) -ne $t.module) {
            Write-Err "canonical 分支的 module 与目标平台不一致，请检查配置。"
            exit 1
        }
        if ($Push) {
            $r = Invoke-Git -Arguments @('push', $t.remote, "$($cfg.canonicalBranch):$($t.remoteBranch)") -AllowFailure
            if ($r.ExitCode -ne 0) {
                Write-Err "推送到 $($t.remote) 失败："
                Write-Host $r.Output
                if ($r.Output -match 'non-fast-forward|rejected') {
                    Write-Warn "两个平台历史不一致时，首次同步需要加 -Force（会覆盖目标平台旧的提交历史）。"
                }
                exit 1
            }
            Write-Info "已推送 $($cfg.canonicalBranch) -> $($t.remote)/$($t.remoteBranch)"
        }
        else {
            Write-Info "将推送 $($cfg.canonicalBranch) -> $($t.remote)/$($t.remoteBranch)"
        }
    }
    else {
        # 派生分支：从 canonical 分支派生，改写 module 行后推送
        $derived = $t.localBranch
        Invoke-Git -Arguments @('branch', '-f', $derived, $cfg.canonicalBranch) | Out-Null
        Invoke-Git -Arguments @('checkout', $derived) | Out-Null

        try {
            $changed = Set-GoModulePath -ModulePath $t.module
            if ($changed) {
                Invoke-Git -Arguments @('add', 'go.mod') | Out-Null
                $msg = if ($Message) { $Message } else { "chore: sync to $($t.name) (module path)" }
                Invoke-Git -Arguments @('commit', '-m', $msg) | Out-Null
                Write-Info "派生分支 $derived：go.mod module 已改写为 $($t.module)"
            }
            else {
                Write-Info "派生分支 $derived：go.mod module 已经是 $($t.module)，无需改写"
            }

            $targetCommit = (Invoke-Git -Arguments @('rev-parse', $derived)).Output

            if ($Push) {
                $args = @('push')
                if ($Force) { $args += '--force' }
                $args += @($t.remote, "${derived}:$($t.remoteBranch)")
                $r = Invoke-Git -Arguments $args -AllowFailure
                if ($r.ExitCode -ne 0) {
                    Write-Err "推送到 $($t.remote) 失败："
                    Write-Host $r.Output
                    if (-not $Force -and $r.Output -match 'non-fast-forward|rejected') {
                        Write-Warn "两个平台历史不一致时，首次同步需要加 -Force（会覆盖目标平台旧的提交历史）。"
                    }
                    exit 1
                }
                Write-Info "已推送 $derived -> $($t.remote)/$($t.remoteBranch)"
            }
            else {
                Write-Info "将推送 $derived -> $($t.remote)/$($t.remoteBranch)"
            }
        }
        finally {
            # 无论如何都要切回 canonical 分支，保证工作区始终是唯一的一份源码
            Invoke-Git -Arguments @('checkout', $cfg.canonicalBranch) | Out-Null
        }
    }

    # ---------------------------------------------------------------- 打标签
    if ($Tag) {
        # 两个平台的同名标签指向各自的提交，本地用不同名字保存避免冲突
        $localTag = if ($t.localBranch -eq $cfg.canonicalBranch) { $Tag } else { "$Tag.$($t.name)" }

        # 本地标签已存在且指向同一提交时直接复用，避免重复创建导致标签对象变化
        $localSha = ''
        $exists = (Invoke-Git -Arguments @('rev-parse', '--verify', '--quiet', "refs/tags/$localTag") -AllowFailure).ExitCode -eq 0
        if ($exists) {
            $localSha = (Invoke-Git -Arguments @('rev-list', '-n', '1', "refs/tags/$localTag")).Output.Trim()
        }
        if ($localSha -ne $targetCommit) {
            Invoke-Git -Arguments @('tag', '-d', $localTag) -AllowFailure | Out-Null
            Invoke-Git -Arguments @('tag', '-a', $localTag, '-m', "release $Tag ($($t.name))", $targetCommit) | Out-Null
            Write-Info "本地标签 $localTag -> $($targetCommit.Substring(0, 7))"
        }
        else {
            Write-Info "本地标签 $localTag 已指向 $($targetCommit.Substring(0, 7))，复用"
        }

        # 远端标签已存在时：指向同一提交就跳过，否则强制更新
        $remoteTag = (Invoke-Git -Arguments @('ls-remote', '--tags', $t.remote, "refs/tags/$Tag") -AllowFailure).Output.Trim()
        if ($remoteTag -and $remoteTag -match [regex]::Escape($targetCommit)) {
            Write-Info "$($t.remote) 上的标签 $Tag 已存在且指向同一提交，跳过推送"
        }
        elseif ($Push) {
            $args = @('push')
            if ($remoteTag) { $args += '--force' }
            $args += @($t.remote, "${localTag}:refs/tags/$Tag")
            $r = Invoke-Git -Arguments $args -AllowFailure
            if ($r.ExitCode -ne 0) {
                Write-Err "推送标签 $Tag 到 $($t.remote) 失败："
                Write-Host $r.Output
                exit 1
            }
            Write-Info "已推送标签 $($t.remote)/$Tag -> $($targetCommit.Substring(0, 7))"
        }
        else {
            Write-Info "将推送标签 $($t.remote)/$Tag -> $($targetCommit.Substring(0, 7))"
        }
    }
}

# 5) 校验两个平台的代码是否一致（go.mod 的 module 行除外）
Write-Step "校验平台一致性"
Invoke-Git -Arguments @('fetch', '--all', '--prune') | Out-Null

$refs = @()
foreach ($t in $cfg.targets) {
    $ref = "$($t.remote)/$($t.remoteBranch)"
    $exists = (Invoke-Git -Arguments @('rev-parse', '--verify', '--quiet', $ref) -AllowFailure).ExitCode -eq 0
    if ($exists) {
        $refs += $ref
    }
    else {
        Write-Warn "远程分支 $ref 尚不存在，跳过校验"
    }
}

if ($refs.Count -ge 2) {
    $diff = Invoke-Git -Arguments @('diff', $refs[0], $refs[1], '--', '.', ':(exclude)go.mod')
    if ($diff.Output.Trim()) {
        Write-Warn "两个平台的代码存在差异（go.mod 除外）："
        Write-Host $diff.Output
    }
    else {
        Write-Info "两个平台代码完全一致（仅 go.mod 的 module 路径不同）"
    }
}

if ($Tag) {
    foreach ($t in $cfg.targets) {
        $r = Invoke-Git -Arguments @('ls-remote', '--tags', $t.remote, "refs/tags/$Tag") -AllowFailure
        if ($r.Output.Trim()) {
            Write-Info "$($t.remote) 标签 $Tag 已存在：$($r.Output.Trim())"
        }
        else {
            Write-Warn "$($t.remote) 上没有找到标签 $Tag"
        }
    }
}

Write-Step "完成"
if (-not $Push) {
    Write-Warn "这是演练结果，确认无误后加 -Push 真正推送。"
}
