# Node-side half of scripts/ci-remote.sh — the Windows CI node runner.
# Runs INSIDE the snapshot the dispatcher just extracted: the scratch tree is
# the directory above this script, the lock sits next to it. This script runs
# the repository's own gate there and leaves nothing behind but Go's caches and
# the provisioned tool directory.
#
# Nothing resident: no service, no listener, no scheduled task. A run is one
# ssh session; when it ends the scratch tree, the lock and the log are gone, so
# the node never keeps a copy of the code (the Gitea on this host is CI-only
# and must not hold it either).
#
# Usage (from the dispatcher; a human can run the same by hand):
#   powershell -NoProfile -ExecutionPolicy Bypass -File scripts\ci-node.ps1 `
#       [-Mode fast|full] [-Tools D:\ci-tools] [-Provision] [-Keep] [-Run REGEX]
#     -Mode       fast = scripts/ci-local.ps1 (build, vet, go test) — the gate
#                 full = scripts/check.ps1 full (+ race, cross-compile, Rust, vuln scans)
#     -Run        instead of the gate, only `go test ./... -run REGEX -count=1`
#                 (a targeted leg on the node; the full gate stays the verdict)
#     -Tools      the node's tool directory (bin\ = gitleaks & co, ffmpeg\bin\ = FFmpeg)
#     -Provision  first make sure FFmpeg is there: the pin in internal/setup/setup.go
#                 (URL, size, SHA256 — one source of truth), downloaded on this host,
#                 verified, extracted; a present install is left alone
#     -Keep       leave the scratch tree in place for inspection
#
# The gate's output goes to a temp file and is streamed back byte-for-byte, then
# REMOTE_RC=<exit code>. The dispatcher decides on the gate's own verdict line,
# not on this process's exit code alone.
param(
    [ValidateSet('fast', 'full')][string]$Mode = 'fast',
    [string]$Tools = 'D:\ci-tools',
    [switch]$Provision,
    [switch]$Keep,
    [string]$Run = ''
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$root = Split-Path -Parent $PSScriptRoot
$lock = "$root.lock"
$log = Join-Path ([IO.Path]::GetTempPath()) "xcut-ci-$PID.log"

# The first version line of an ffprobe, or $null. Through cmd.exe so the
# native stderr is cmd's to drop: under Stop, PowerShell 5.1 turns redirected
# native stderr into a terminating ErrorRecord, which a version banner must
# never be able to do.
function FFProbeBanner([string]$exe) {
    $line = & cmd.exe /c "`"$exe`" -version 2>nul" | Select-Object -First 1
    return "$line"
}

function Install-PinnedFFmpeg([string]$Dest) {
    $ffprobe = Join-Path $Dest 'bin\ffprobe.exe'
    if (Test-Path $ffprobe) {
        Write-Output "== ffmpeg: present ($(FFProbeBanner $ffprobe))"
        return
    }
    # The pin lives in the product's own installer: bumping it there moves CI too.
    $src = Get-Content -Raw (Join-Path $root 'internal\setup\setup.go')
    $m = [regex]::Match($src, '(?s)FFmpegPin = Pin\{\s*URL:\s*"([^"]+)".*?SHA256:\s*"([0-9a-f]{64})".*?Bytes:\s*(\d+)')
    if (-not $m.Success) { throw "could not read FFmpegPin (URL/SHA256/Bytes) from internal/setup/setup.go" }
    $url = $m.Groups[1].Value; $sha = $m.Groups[2].Value; $bytes = [int64]$m.Groups[3].Value
    $name = ($url -split '/')[-1]
    New-Item -ItemType Directory -Force -Path $Dest | Out-Null
    $zip = Join-Path $Dest $name
    Remove-Item -Recurse -Force -ErrorAction SilentlyContinue (Join-Path $Dest 'extract') # the 7z attempt this replaced
    # A zip left by an earlier attempt is reused only while it still matches
    # the pin; anything else is fetched again.
    if (Test-Path $zip) {
        $hash = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLowerInvariant()
        if ((Get-Item $zip).Length -ne $bytes -or $hash -ne $sha) { Remove-Item $zip -Force }
    }
    if (Test-Path $zip) {
        Write-Output "== ffmpeg: reusing the verified download already on this node"
    } else {
        Write-Output "== ffmpeg: downloading the pinned build ($([math]::Round($bytes/1MB)) MB, SHA256 $($sha.Substring(0,12))...)"
        Invoke-WebRequest -Uri $url -OutFile $zip -UseBasicParsing -TimeoutSec 900
    }
    try {
        $got = (Get-Item $zip).Length
        if ($got -ne $bytes) { throw "FFmpeg pin: download is $got bytes, pin says $bytes" }
        $hash = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($hash -ne $sha) { throw "FFmpeg pin: SHA256 $hash does not match the pin" }
        # Exactly the two tools, found the way the product's installer finds them
        # (internal/setup/setup.go, extractTools): by file name at any depth. The
        # pinned archive wraps them in a versioned top directory, so a fixed
        # "bin\ffmpeg.exe" pattern finds nothing (measured on win-devops).
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        $archive = [IO.Compression.ZipFile]::OpenRead($zip)
        try {
            $found = @{}
            foreach ($e in $archive.Entries) {
                $leaf = [IO.Path]::GetFileName($e.FullName)
                if ($leaf -eq 'ffmpeg.exe' -or $leaf -eq 'ffprobe.exe') { $found[$leaf] = $e }
            }
            New-Item -ItemType Directory -Force -Path (Join-Path $Dest 'bin') | Out-Null
            foreach ($exe in 'ffmpeg.exe', 'ffprobe.exe') {
                if (-not $found.ContainsKey($exe)) { throw "FFmpeg archive has no $exe" }
                [IO.Compression.ZipFileExtensions]::ExtractToFile($found[$exe], (Join-Path $Dest "bin\$exe"), $true)
            }
        } finally { $archive.Dispose() }
    } catch {
        # A refused artifact never stays to be tripped over again.
        Remove-Item -Force -ErrorAction SilentlyContinue $zip
        throw
    }
    Remove-Item $zip -Force
    Write-Output "== ffmpeg: installed ($(FFProbeBanner $ffprobe))"
}

$rc = 1
try {
    foreach ($d in @((Join-Path $Tools 'bin'), (Join-Path $Tools 'ffmpeg\bin'))) {
        if (Test-Path $d) { $env:PATH = "$d;$env:PATH" }
    }
    # No visible windows from tests or smoke steps (AGENTS.md rule 7): the gate
    # and every child it spawns run under a hidden console.
    $env:CI = '1'
    $env:XNIGHTOPS_CI = '1'

    if ($Provision) { Install-PinnedFFmpeg (Join-Path $Tools 'ffmpeg') }

    if ($Run) {
        $gateCmd = "go test ./... -run `"$Run`" -count=1"
        Write-Output "== ci-node: targeted go test -run $Run in $root (log: $log)"
    } else {
        $gate = if ($Mode -eq 'fast') { 'scripts\ci-local.ps1' } else { 'scripts\check.ps1 full' }
        $gateCmd = "powershell -NoProfile -ExecutionPolicy Bypass -File `"$gate`""
        Write-Output "== ci-node: $Mode gate in $root (log: $log)"
    }
    # The handle is asked for before the wait: on Windows PowerShell 5.1 a
    # Process never queried for its handle can report a null ExitCode, and a
    # null here would read as a pass.
    $p = Start-Process -FilePath 'cmd.exe' `
        -ArgumentList "/c $gateCmd > `"$log`" 2>&1" `
        -WorkingDirectory $root -WindowStyle Hidden -PassThru
    $null = $p.Handle
    $p.WaitForExit()
    $rc = $p.ExitCode
    if ($null -eq $rc) { Write-Warning "ci-node: the gate left no exit code — treated as failure"; $rc = 1 }

    # Stream the log back raw: no re-decoding, so what the gate wrote is what
    # the dispatcher's log holds.
    $out = [Console]::OpenStandardOutput()
    $fs = [IO.File]::OpenRead($log)
    try { $fs.CopyTo($out) } finally { $fs.Dispose() }
}
catch {
    # A failure before or after the gate still answers with a verdict line —
    # silence would leave the dispatcher to guess. ASCII only: this output
    # crosses a PowerShell 5.1 console whose encoding is not UTF-8.
    Write-Output "== ci-node: FAILED - $($_.Exception.Message)"
    $rc = 1
}
finally {
    Remove-Item -Force -ErrorAction SilentlyContinue $log
    Remove-Item -Force -ErrorAction SilentlyContinue $lock
    if (-not $Keep) {
        Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $root
        # Long paths or a still-open handle can survive the first pass; say so
        # rather than let the next run extract into a half-old tree.
        if (Test-Path $root) {
            & cmd.exe /c "rmdir /s /q `"$root`" 2>nul" | Out-Null
            if (Test-Path $root) { Write-Output "== ci-node: could not remove $root — remove it by hand before the next run" }
        }
    }
}
$tail = [Text.Encoding]::ASCII.GetBytes("`nREMOTE_RC=$rc`n")
$out = [Console]::OpenStandardOutput()
$out.Write($tail, 0, $tail.Length)
$out.Flush()
exit $rc
