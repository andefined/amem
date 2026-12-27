<#
.SYNOPSIS
Starts what amem needs on Windows: Redis (in Docker), Ollama and the embedding model.
.DESCRIPTION
Safe to run again at any time. If scripts are blocked, run it with:
powershell -ExecutionPolicy Bypass -File start.ps1
.PARAMETER Login
Also start everything at every login.
.PARAMETER NoLogin
Stop doing that.
#>
param([switch]$Login, [switch]$NoLogin)

$ErrorActionPreference = 'Stop'
$url = if ($env:AMEM_OLLAMA_URL) { $env:AMEM_OLLAMA_URL.TrimEnd('/') } else { 'http://127.0.0.1:11434' }
$model = if ($env:AMEM_MODEL) { $env:AMEM_MODEL } else { 'bge-m3' }

function Say($text) { Write-Host "amem: $text" }

# Runs a program silently and reports whether it succeeded. Windows PowerShell 5
# would otherwise turn anything the program writes to stderr into an exception.
function Test-Run([scriptblock]$Command) {
    $ErrorActionPreference = 'Continue'
    try { & $Command *> $null; return $LASTEXITCODE -eq 0 } catch { return $false }
}

function Wait-For([int]$Seconds, [scriptblock]$Check) {
    for ($i = 0; $i -lt $Seconds; $i++) {
        if (& $Check) { return $true }
        Start-Sleep -Seconds 1
    }
    return $false
}

function Start-Redis {
    if ($env:AMEM_REDIS_URL) { Say 'AMEM_REDIS_URL is set, so Redis is yours to run'; return }
    # Next to this script in a release archive, one level up in the repository.
    $compose = Join-Path $PSScriptRoot 'compose.yml'
    if (-not (Test-Path $compose)) { $compose = Join-Path (Split-Path $PSScriptRoot) 'compose.yml' }
    if (-not (Test-Path $compose)) { throw 'compose.yml not found' }
    if (-not (Get-Command docker -ErrorAction SilentlyContinue)) {
        throw 'Docker is not installed: https://docs.docker.com/get-docker/'
    }
    if (-not (Test-Run { docker info })) {
        $desktop = "$env:ProgramFiles\Docker\Docker\Docker Desktop.exe"
        if (Test-Path $desktop) { Say 'starting Docker'; Start-Process $desktop }
        if (-not (Wait-For 120 { Test-Run { docker info } })) { throw 'Docker is not running (see: docker info)' }
    }
    if (-not (Test-Run { docker compose -f $compose up -d })) {
        throw "Redis did not start; see: docker compose -f `"$compose`" up"
    }
    if (-not (Wait-For 30 { Test-Run { docker compose -f $compose exec -T redis redis-cli ping } })) {
        throw 'Redis did not answer'
    }
    Say 'Redis is ready'
}

function Test-Ollama {
    try { $null = Invoke-RestMethod "$url/api/version" -TimeoutSec 3; return $true } catch { return $false }
}

# Without Ollama amem still works by keyword, so problems here are only warnings.
function Start-Ollama {
    $env:OLLAMA_HOST = $url
    if (-not (Test-Ollama)) {
        if (-not (Get-Command ollama -ErrorAction SilentlyContinue)) {
            Say "warning: Ollama is not at $url and not installed: https://ollama.com"
            return
        }
        Say 'starting Ollama'
        Start-Process ollama -ArgumentList 'serve' -WindowStyle Hidden
        if (-not (Wait-For 30 { Test-Ollama })) { Say "warning: Ollama did not answer at $url"; return }
    }
    try {
        $body = @{ model = $model } | ConvertTo-Json
        $null = Invoke-RestMethod "$url/api/show" -Method Post -Body $body -ContentType 'application/json' -TimeoutSec 10
    } catch {
        Say "downloading the model $model"
        if (-not (Test-Run { ollama pull $model })) { Say "warning: could not download $model"; return }
    }
    Say "Ollama is ready with $model"
}

function Get-Shortcut { Join-Path ([Environment]::GetFolderPath('Startup')) 'amem.lnk' }

if ($NoLogin) {
    $link = Get-Shortcut
    if (Test-Path $link) { Remove-Item $link }
    Say 'will not start at login'
    exit 0
}

Start-Redis
Start-Ollama

if ($Login) {
    # A shortcut in the Startup folder needs no administrator rights.
    $shortcut = (New-Object -ComObject WScript.Shell).CreateShortcut((Get-Shortcut))
    $shortcut.TargetPath = 'powershell.exe'
    $shortcut.Arguments = "-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File `"$PSCommandPath`""
    $shortcut.Save()
    Say 'will start at login; undo with -NoLogin'
}
