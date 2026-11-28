#Requires -RunAsAdministrator
<#
.SYNOPSIS
Install restic-ops on Windows hosts.

.DESCRIPTION
This script builds or copies restic-ops.exe into the target directory.
It creates the conf.d, secrets, logs, and locks subdirectories.
It restricts directory permissions with universal Windows SIDs.
It generates config.toml when absent.
When you pass -RegisterTask, it registers a daily scheduled task under NT AUTHORITY\SYSTEM.

.PARAMETER InstallDir
Target directory for restic-ops.exe and config.toml. The default path is C:\restic.

.PARAMETER SkipBuild
Install a prebuilt restic-ops.exe from the script directory instead of building with Go.

.PARAMETER RegisterTask
Register or update a daily scheduled task under NT AUTHORITY\SYSTEM.

.PARAMETER Version
Optional version string embedded into restic-ops.exe during build.
#>

[CmdletBinding()]
param(
    [string]$InstallDir = "C:\restic",
    [switch]$SkipBuild,
    [switch]$RegisterTask,
    [string]$Version = ""
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

if ([string]::IsNullOrWhiteSpace($InstallDir)) {
    throw "InstallDir must not be empty."
}
if ($InstallDir -match '[\x00-\x1F"]') {
    throw "InstallDir must not contain quotes or control characters."
}

$InstallDir = $InstallDir.Trim()
if ($InstallDir -notmatch '^[A-Za-z]:[\\/]' -and $InstallDir -notmatch '^[\\/]{2}[^\\/]+[\\/][^\\/]+') {
    throw "InstallDir must be an absolute drive path or UNC path."
}
if ($InstallDir -match '^[A-Za-z]:[\\/]*\z' -or $InstallDir -match '^[\\/]{2}[^\\/]+[\\/][^\\/]+[\\/]*\z' -or $InstallDir -match '^[\\/]+\z') {
    throw "InstallDir must not be a drive root or UNC share root."
}

$ResolvedInstallDir = [System.IO.Path]::GetFullPath($InstallDir)
if ($ResolvedInstallDir -match '^[A-Za-z]:[\\/]*\z' -or $ResolvedInstallDir -match '^[\\/]{2}[^\\/]+[\\/][^\\/]+[\\/]*\z' -or $ResolvedInstallDir -match '^[\\/]+\z') {
    throw "InstallDir must not resolve to a drive root or UNC share root."
}

$InstallDir = $ResolvedInstallDir.TrimEnd('\', '/')
if ([string]::IsNullOrWhiteSpace($InstallDir) -or $InstallDir -match '^[A-Za-z]:\z' -or $InstallDir -match '^[\\/]{2}[^\\/]+[\\/][^\\/]+\z') {
    throw "InstallDir must not be a drive root or UNC share root."
}

if (-not [string]::IsNullOrWhiteSpace($Version) -and $Version -notmatch '^[A-Za-z0-9._+-]+\z') {
    throw "Version must match ^[A-Za-z0-9._+-]+\z."
}

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$BuiltBin = Join-Path $ScriptDir "restic-ops.exe"
$BinaryDest = Join-Path $InstallDir "restic-ops.exe"
$ConfDDir = Join-Path $InstallDir "conf.d"
$SecretsDir = Join-Path $InstallDir "secrets"
$LogsDir = Join-Path $InstallDir "logs"
$LocksDir = Join-Path $InstallDir "locks"
$ConfigFile = Join-Path $InstallDir "config.toml"
$ResticBin = Join-Path $InstallDir "restic.exe"

$StagingDir = $null
try {
    if (-not $SkipBuild) {
        if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
            throw "Go compiler is not in PATH. Install Go or pass -SkipBuild."
        }

        $TargetArch = ""
        $goHostArch = & go env GOHOSTARCH 2>$null
        if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($goHostArch)) {
            $TargetArch = ([string]$goHostArch).Trim()
        } else {
            $RawArch = [Environment]::GetEnvironmentVariable("PROCESSOR_ARCHITEW6432")
            if ([string]::IsNullOrWhiteSpace($RawArch)) {
                $RawArch = [Environment]::GetEnvironmentVariable("PROCESSOR_ARCHITECTURE")
            }
            if ($null -ne $RawArch -and $RawArch.ToUpperInvariant() -eq "ARM64") {
                $TargetArch = "arm64"
            } else {
                $TargetArch = "amd64"
            }
        }

        $LdFlags = "-s -w"
        if (-not [string]::IsNullOrWhiteSpace($Version)) {
            $LdFlags = "-s -w -X main.version=$Version"
        }

        $StagingDir = Join-Path ([System.IO.Path]::GetTempPath()) ("restic-ops-build-" + [System.Guid]::NewGuid().ToString("N"))
        New-Item -ItemType Directory -Path $StagingDir -Force | Out-Null
        $BuiltBin = Join-Path $StagingDir "restic-ops.exe"

        Write-Host "Building static binary restic-ops.exe for Windows ($TargetArch)..."
        $PrevCGO = $env:CGO_ENABLED
        $PrevGOOS = $env:GOOS
        $PrevGOARCH = $env:GOARCH
        Push-Location $ScriptDir
        try {
            $env:CGO_ENABLED = "0"
            $env:GOOS = "windows"
            $env:GOARCH = $TargetArch
            & go build -trimpath "-ldflags=$LdFlags" -o $BuiltBin .\cmd\restic-ops
            if ($LASTEXITCODE -ne 0) {
                throw "go build failed with exit code $LASTEXITCODE."
            }
        } finally {
            Pop-Location
            if ($null -eq $PrevCGO) {
                Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
            } else {
                $env:CGO_ENABLED = $PrevCGO
            }
            if ($null -eq $PrevGOOS) {
                Remove-Item Env:GOOS -ErrorAction SilentlyContinue
            } else {
                $env:GOOS = $PrevGOOS
            }
            if ($null -eq $PrevGOARCH) {
                Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
            } else {
                $env:GOARCH = $PrevGOARCH
            }
        }
    }

    if (-not (Test-Path -LiteralPath $BuiltBin)) {
        throw "The binary does not exist at $BuiltBin."
    }

    if (-not (Test-Path -LiteralPath $InstallDir)) {
        New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    }

    # Restrict InstallDir immediately so standard users cannot replace restic-ops.exe or config.toml.
    # Universal SIDs: *S-1-5-18 (SYSTEM), *S-1-5-32-544 (Administrators), *S-1-5-32-545 (Users).
    Write-Host "Restricting NTFS permissions on $InstallDir..."
    & icacls $InstallDir /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" "*S-1-5-32-545:(OI)(CI)RX" | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "icacls failed on $InstallDir."
    }

    foreach ($dir in @($ConfDDir, $SecretsDir, $LogsDir, $LocksDir)) {
        if (-not (Test-Path -LiteralPath $dir)) {
            New-Item -ItemType Directory -Path $dir -Force | Out-Null
        }
    }

    $ResolvedSrc = (Resolve-Path -LiteralPath $BuiltBin).ProviderPath
    if (Test-Path -LiteralPath $BinaryDest) {
        $ResolvedDest = (Resolve-Path -LiteralPath $BinaryDest).ProviderPath
    } else {
        $ResolvedDest = [System.IO.Path]::GetFullPath($BinaryDest)
    }

    if (-not [string]::Equals($ResolvedSrc, $ResolvedDest, [System.StringComparison]::OrdinalIgnoreCase)) {
        Copy-Item -LiteralPath $BuiltBin -Destination $BinaryDest -Force
        Write-Host "Installed $BinaryDest."
    } else {
        Write-Host "Binary is already at $BinaryDest."
    }

    # Restrict the binary itself so pre-existing files cannot retain loose write permissions.
    & icacls $BinaryDest /inheritance:r /grant:r "*S-1-5-18:F" "*S-1-5-32-544:F" "*S-1-5-32-545:RX" | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "icacls failed on $BinaryDest."
    }

    # Allow standard users to read conf.d for restic-ops inspect. Restrict writes to SYSTEM and Administrators.
    Write-Host "Restricting NTFS permissions on $ConfDDir..."
    & icacls $ConfDDir /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" "*S-1-5-32-545:(OI)(CI)RX" /T | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "icacls failed on $ConfDDir."
    }

    # Restrict secrets, logs, and locks to SYSTEM and Administrators only.
    foreach ($privDir in @($SecretsDir, $LogsDir, $LocksDir)) {
        Write-Host "Restricting NTFS permissions on $privDir..."
        & icacls $privDir /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" /T | Out-Null
        if ($LASTEXITCODE -ne 0) {
            throw "icacls failed on $privDir."
        }
    }

    foreach ($sec in @("repo", "repo_pass", "access_key", "secret_key")) {
        $secPath = Join-Path $SecretsDir $sec
        if (-not (Test-Path -LiteralPath $secPath)) {
            New-Item -ItemType File -Path $secPath -Force | Out-Null
            Write-Host "Created empty secret file: $secPath"
        }
    }

    if (-not (Test-Path -LiteralPath $ConfigFile)) {
        Write-Host "Generating starter configuration at $ConfigFile..."
        & $BinaryDest init-config --detect --template windows --config-dir $InstallDir --output $ConfigFile
        if ($LASTEXITCODE -ne 0) {
            throw "init-config failed with exit code $LASTEXITCODE."
        }
    } else {
        Write-Host "Keeping existing configuration at $ConfigFile."
    }

    & icacls $ConfigFile /inheritance:r /grant:r "*S-1-5-18:F" "*S-1-5-32-544:F" "*S-1-5-32-545:RX" | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "icacls failed on $ConfigFile."
    }

    if (-not (Test-Path -LiteralPath $ResticBin)) {
        Write-Warning "The directory does not contain restic.exe at $ResticBin. Save restic.exe for Windows at $ResticBin."
    }

    if ($RegisterTask) {
        $TaskName = "restic-ops Daily Backup"
        $Action = New-ScheduledTaskAction -Execute $BinaryDest -Argument "--config `"$ConfigFile`" --quiet backup"
        $Trigger = New-ScheduledTaskTrigger -Daily -At 3:00AM
        $Principal = New-ScheduledTaskPrincipal -UserId "NT AUTHORITY\SYSTEM" -LogonType ServiceAccount -RunLevel Highest
        $Settings = New-ScheduledTaskSettingsSet `
            -StartWhenAvailable `
            -AllowStartIfOnBatteries `
            -DontStopIfGoingOnBatteries `
            -RunOnlyIfNetworkAvailable `
            -MultipleInstances IgnoreNew `
            -ExecutionTimeLimit (New-TimeSpan -Hours 12)

        Register-ScheduledTask -TaskName $TaskName -Action $Action -Trigger $Trigger -Principal $Principal -Settings $Settings -Force | Out-Null
        Write-Host "Registered scheduled task '$TaskName' under NT AUTHORITY\SYSTEM."
    }

    Write-Host ""
    Write-Host "Installation complete."
    Write-Host "Next steps:"
    Write-Host "  1. Save restic.exe at $ResticBin."
    Write-Host "  2. Populate secret files in $SecretsDir (repo, repo_pass, access_key, secret_key)."
    Write-Host "  3. Review $ConfigFile. Edit targets, excludes, telemetry, and auto_update."
    Write-Host "  4. Validate the configuration: & `"$BinaryDest`" --config `"$ConfigFile`" validate"
} finally {
    if ($null -ne $StagingDir -and (Test-Path -LiteralPath $StagingDir)) {
        Remove-Item -LiteralPath $StagingDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
