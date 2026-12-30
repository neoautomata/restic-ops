#Requires -RunAsAdministrator
<#
.SYNOPSIS
Install restic-ops on Windows hosts.

.DESCRIPTION
This script installs a prebuilt restic-ops.exe from the script directory when present, or builds it with Go.
It creates the conf.d, secrets, logs, and locks subdirectories.
It restricts directory permissions with universal Windows SIDs.
It generates config.toml when absent.
When you pass -RegisterTask, it registers a daily scheduled task under NT AUTHORITY\SYSTEM.

.PARAMETER InstallDir
Target directory for restic-ops.exe and config.toml. The default path is C:\restic.

.PARAMETER SkipBuild
Require a prebuilt restic-ops.exe in the script directory and fail if absent.

.PARAMETER RegisterTask
Register or update a daily scheduled task under NT AUTHORITY\SYSTEM.

.PARAMETER Version
Optional version override embedded into restic-ops.exe during build. When omitted, the installer embeds the Git commit UTC timestamp and 7-character hash as YYYY.MM.DD_HHMM-<commit> (or the current UTC timestamp YYYY.MM.DD_HHMM outside Git).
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

function Get-ExistingAttributes {
    param(
        [Parameter(Mandatory = $true)]
        [string]$Path
    )

    try {
        return [System.IO.File]::GetAttributes($Path)
    } catch [System.IO.FileNotFoundException] {
        return $null
    } catch [System.IO.DirectoryNotFoundException] {
        return $null
    }
}

function Assert-NoReparseAncestors {
    param(
        [Parameter(Mandatory = $true)]
        [string]$Path
    )

    $fullPath = [System.IO.Path]::GetFullPath($Path).TrimEnd('\', '/')
    $root = [System.IO.Path]::GetPathRoot($fullPath)
    $rootTrimmed = if ($null -ne $root) { $root.TrimEnd('\', '/') } else { "" }

    $ancestors = New-Object System.Collections.Generic.List[string]
    $cur = [System.IO.Path]::GetDirectoryName($fullPath)
    while (-not [string]::IsNullOrEmpty($cur)) {
        $curTrimmed = $cur.TrimEnd('\', '/')
        if ($curTrimmed -eq $rootTrimmed) {
            break
        }
        $ancestors.Add($curTrimmed)
        $cur = [System.IO.Path]::GetDirectoryName($curTrimmed)
    }

    for ($i = $ancestors.Count - 1; $i -ge 0; $i--) {
        $anc = $ancestors[$i]
        $attrs = Get-ExistingAttributes -Path $anc
        if ($null -eq $attrs) {
            continue
        }
        if (($attrs -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) {
            throw "Ancestor path $anc must not be a symlink or junction."
        }
        if (($attrs -band [System.IO.FileAttributes]::Directory) -eq 0) {
            throw "Ancestor path $anc must be a directory."
        }
    }
}

function Assert-NotReparsePoint {
    param(
        [Parameter(Mandatory = $true)]
        [string]$Path,
        [ValidateSet("File", "Directory")]
        [Parameter(Mandatory = $true)]
        [string]$ExpectedType
    )

    $fullPath = [System.IO.Path]::GetFullPath($Path).TrimEnd('\', '/')
    Assert-NoReparseAncestors -Path $fullPath

    $attrs = Get-ExistingAttributes -Path $fullPath
    if ($null -eq $attrs) {
        return
    }
    if (($attrs -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) {
        throw "Path $fullPath must not be a symlink or junction."
    }
    $isDir = (($attrs -band [System.IO.FileAttributes]::Directory) -ne 0)
    if ($ExpectedType -eq "Directory" -and -not $isDir) {
        throw "Path $fullPath must be a directory."
    }
    if ($ExpectedType -eq "File" -and $isDir) {
        throw "Path $fullPath must be a file, not a directory."
    }
}

function Invoke-SetAclWithRecovery {
    param(
        [Parameter(Mandatory = $true)]
        [string]$Path,
        [Parameter(Mandatory = $true)]
        [System.Security.AccessControl.FileSystemSecurity]$Acl
    )

    try {
        Set-Acl -LiteralPath $Path -AclObject $Acl
    } catch {
        $ex = $_.Exception
        $isAccessDenied = ($ex -is [System.UnauthorizedAccessException]) -or
            ($null -ne $ex.InnerException -and $ex.InnerException -is [System.UnauthorizedAccessException])
        if (-not $isAccessDenied) {
            throw
        }

        # Take ownership as Administrators when a restrictive DACL blocks Set-Acl.
        & takeown /F $Path /A | Out-Null
        if ($LASTEXITCODE -ne 0) {
            throw "takeown failed on $Path."
        }
        Set-Acl -LiteralPath $Path -AclObject $Acl
    }
}

function Set-RestrictedFileAcl {
    param(
        [Parameter(Mandatory = $true)]
        [string]$Path,
        [switch]$AllowUsersRead
    )

    Assert-NotReparsePoint -Path $Path -ExpectedType File

    $acl = New-Object System.Security.AccessControl.FileSecurity
    $acl.SetAccessRuleProtection($true, $false)

    $noInherit = [System.Security.AccessControl.InheritanceFlags]::None
    $noProp = [System.Security.AccessControl.PropagationFlags]::None
    $allow = [System.Security.AccessControl.AccessControlType]::Allow
    $full = [System.Security.AccessControl.FileSystemRights]::FullControl
    $readExec = [System.Security.AccessControl.FileSystemRights]::ReadAndExecute

    $sysSid = New-Object System.Security.Principal.SecurityIdentifier("S-1-5-18")
    $adminSid = New-Object System.Security.Principal.SecurityIdentifier("S-1-5-32-544")
    $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($sysSid, $full, $noInherit, $noProp, $allow)))
    $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($adminSid, $full, $noInherit, $noProp, $allow)))
    if ($AllowUsersRead) {
        $usersSid = New-Object System.Security.Principal.SecurityIdentifier("S-1-5-32-545")
        $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($usersSid, $readExec, $noInherit, $noProp, $allow)))
    }

    Invoke-SetAclWithRecovery -Path $Path -Acl $acl
}

function Set-RestrictedDirectoryAcl {
    param(
        [Parameter(Mandatory = $true)]
        [string]$Path,
        [switch]$AllowUsersRead,
        [switch]$Recurse
    )

    $fullPath = [System.IO.Path]::GetFullPath($Path).TrimEnd('\', '/')
    Assert-NotReparsePoint -Path $fullPath -ExpectedType Directory

    $acl = New-Object System.Security.AccessControl.DirectorySecurity
    $acl.SetAccessRuleProtection($true, $false)

    $inherit = [System.Security.AccessControl.InheritanceFlags]::ContainerInherit -bor [System.Security.AccessControl.InheritanceFlags]::ObjectInherit
    $noProp = [System.Security.AccessControl.PropagationFlags]::None
    $allow = [System.Security.AccessControl.AccessControlType]::Allow
    $full = [System.Security.AccessControl.FileSystemRights]::FullControl
    $readExec = [System.Security.AccessControl.FileSystemRights]::ReadAndExecute

    $sysSid = New-Object System.Security.Principal.SecurityIdentifier("S-1-5-18")
    $adminSid = New-Object System.Security.Principal.SecurityIdentifier("S-1-5-32-544")
    $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($sysSid, $full, $inherit, $noProp, $allow)))
    $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($adminSid, $full, $inherit, $noProp, $allow)))
    if ($AllowUsersRead) {
        $usersSid = New-Object System.Security.Principal.SecurityIdentifier("S-1-5-32-545")
        $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($usersSid, $readExec, $inherit, $noProp, $allow)))
    }

    Invoke-SetAclWithRecovery -Path $fullPath -Acl $acl

    if (-not $Recurse) {
        return
    }

    $pending = New-Object System.Collections.Generic.Queue[string]
    $pending.Enqueue($fullPath)

    while ($pending.Count -gt 0) {
        $cur = $pending.Dequeue()
        foreach ($entry in [System.IO.Directory]::EnumerateFileSystemEntries($cur)) {
            # Check reparse attributes on each direct child before modifying its ACL or descending.
            $attrs = [System.IO.File]::GetAttributes($entry)
            if (($attrs -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) {
                throw "Descendant path $entry must not be a symlink or junction."
            }
            if (($attrs -band [System.IO.FileAttributes]::Directory) -ne 0) {
                $childDirAcl = New-Object System.Security.AccessControl.DirectorySecurity
                $childDirAcl.SetAccessRuleProtection($false, $false)
                Invoke-SetAclWithRecovery -Path $entry -Acl $childDirAcl
                $pending.Enqueue($entry)
            } else {
                $childFileAcl = New-Object System.Security.AccessControl.FileSecurity
                $childFileAcl.SetAccessRuleProtection($false, $false)
                Invoke-SetAclWithRecovery -Path $entry -Acl $childFileAcl
            }
        }
    }
}

function Assert-GoVersion {
    param(
        [Parameter(Mandatory = $true)]
        [string]$GoModPath
    )

    if (-not (Test-Path -LiteralPath $GoModPath -PathType Leaf)) {
        throw "Cannot read Go version directive from $GoModPath."
    }

    $wantMaj = $null
    $wantMin = $null
    $wantPat = 0
    foreach ($line in [System.IO.File]::ReadLines($GoModPath)) {
        if ($line -match '^go\s+([0-9]+)\.([0-9]+)(?:\.([0-9]+))?(?:\s|$)') {
            $wantMaj = [int]$Matches[1]
            $wantMin = [int]$Matches[2]
            if ($Matches[3]) {
                $wantPat = [int]$Matches[3]
            }
            break
        }
    }

    if ($null -eq $wantMaj) {
        throw "Cannot read Go version directive from $GoModPath."
    }

    $wantStr = "$wantMaj.$wantMin.$wantPat"
    $haveRaw = & go env GOVERSION 2>$null
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace($haveRaw)) {
        throw "Cannot read installed Go version from go env GOVERSION."
    }
    $haveRaw = ([string]$haveRaw).Trim()

    if ($haveRaw -notmatch '^go([0-9]+)\.([0-9]+)(?:\.([0-9]+))?([^\s]*)') {
        throw "Cannot parse installed Go version: $haveRaw."
    }

    $haveMaj = [int]$Matches[1]
    $haveMin = [int]$Matches[2]
    $havePat = if ($Matches[3]) { [int]$Matches[3] } else { 0 }
    $haveSuffix = if ($Matches[4]) { $Matches[4] } else { "" }
    $havePrerelease = ($haveSuffix -match '^(alpha|beta|rc)')

    $ok = $false
    if ($haveMaj -gt $wantMaj) {
        $ok = $true
    } elseif ($haveMaj -eq $wantMaj) {
        if ($haveMin -gt $wantMin) {
            $ok = $true
        } elseif ($haveMin -eq $wantMin) {
            if ($havePat -gt $wantPat) {
                $ok = $true
            } elseif ($havePat -eq $wantPat -and -not $havePrerelease) {
                $ok = $true
            }
        }
    }

    if (-not $ok) {
        throw "Installed Go $haveRaw does not meet Go $wantStr in $GoModPath."
    }
}

function Resolve-BuildVersion {
    param(
        [string]$ExplicitVersion = "",
        [Parameter(Mandatory = $true)]
        [string]$RepoDir
    )

    if (-not [string]::IsNullOrWhiteSpace($ExplicitVersion)) {
        return $ExplicitVersion.Trim()
    }

    if (Get-Command git -ErrorAction SilentlyContinue) {
        $rawMeta = & git -C $RepoDir log -1 --format="%ct %H" 2>$null
        if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($rawMeta)) {
            $candidate = ([string]$rawMeta).Trim()
            if ($candidate -match '^(\d+)\s+([0-9a-fA-F]{7,})\z') {
                $epoch = [int64]$Matches[1]
                $commit = $Matches[2].Substring(0, 7).ToLowerInvariant()
                $stamp = [DateTimeOffset]::FromUnixTimeSeconds($epoch).UtcDateTime.ToString("yyyy.MM.dd_HHmm")
                return "$stamp-$commit"
            }
        }
    }
    return (Get-Date).ToUniversalTime().ToString("yyyy.MM.dd_HHmm")
}

if ([string]::IsNullOrWhiteSpace($InstallDir)) {
    throw "InstallDir must not be empty."
}
if ($InstallDir -match '[\x00-\x1F"]') {
    throw "InstallDir must not contain quotes or control characters."
}
if ($InstallDir -match '[\[\]\*\?]') {
    throw "InstallDir must not contain PowerShell wildcard characters."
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
$SecretNames = @("repo", "repo_pass", "access_key", "secret_key")

$StagingDir = $null
$InFlightTempBinary = $null
try {
    $UsePrebuilt = $SkipBuild.IsPresent
    if (-not $UsePrebuilt -and (Test-Path -LiteralPath $BuiltBin -PathType Leaf)) {
        $UsePrebuilt = $true
        Write-Host "Found prebuilt binary at $BuiltBin. Skipping Go build."
    }

    if (-not $UsePrebuilt) {
        if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
            throw "PATH does not contain go. Install Go or place restic-ops.exe beside install.ps1."
        }
        Assert-GoVersion -GoModPath (Join-Path $ScriptDir "go.mod")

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

        $EffectiveVersion = Resolve-BuildVersion -ExplicitVersion $Version -RepoDir $ScriptDir
        $LdFlags = "-s -w -X main.version=$EffectiveVersion"

        $StagingDir = Join-Path ([System.IO.Path]::GetTempPath()) ("restic-ops-build-" + [System.Guid]::NewGuid().ToString("N"))
        New-Item -ItemType Directory -Path $StagingDir -Force | Out-Null
        $BuiltBin = Join-Path $StagingDir "restic-ops.exe"

        Write-Host "Building static binary restic-ops.exe ($EffectiveVersion) for Windows ($TargetArch)..."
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

    if (Test-Path -LiteralPath $BuiltBin -PathType Container) {
        throw "The binary path $BuiltBin must be a file, not a directory."
    }
    if (-not (Test-Path -LiteralPath $BuiltBin -PathType Leaf)) {
        throw "The binary does not exist at $BuiltBin."
    }
    $BuiltAttrs = Get-ExistingAttributes -Path $BuiltBin
    if ($null -ne $BuiltAttrs -and ($BuiltAttrs -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) {
        throw "The binary path $BuiltBin must not be a symlink or junction."
    }

    # Check all managed paths and ancestors before creating directories or modifying ACLs.
    Assert-NotReparsePoint -Path $InstallDir -ExpectedType Directory
    foreach ($dir in @($ConfDDir, $SecretsDir, $LogsDir, $LocksDir)) {
        Assert-NotReparsePoint -Path $dir -ExpectedType Directory
    }
    Assert-NotReparsePoint -Path $BinaryDest -ExpectedType File
    Assert-NotReparsePoint -Path $ConfigFile -ExpectedType File
    foreach ($sec in $SecretNames) {
        $secPath = Join-Path $SecretsDir $sec
        Assert-NotReparsePoint -Path $secPath -ExpectedType File
    }

    if (-not (Test-Path -LiteralPath $InstallDir -PathType Container)) {
        New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    }

    # Restrict InstallDir immediately so standard users cannot replace restic-ops.exe or config.toml.
    # Universal SIDs: S-1-5-18 (SYSTEM), S-1-5-32-544 (Administrators), S-1-5-32-545 (Users).
    Write-Host "Restricting NTFS permissions on $InstallDir..."
    Set-RestrictedDirectoryAcl -Path $InstallDir -AllowUsersRead

    foreach ($dir in @($ConfDDir, $SecretsDir, $LogsDir, $LocksDir)) {
        Assert-NotReparsePoint -Path $dir -ExpectedType Directory
        if (-not (Test-Path -LiteralPath $dir -PathType Container)) {
            New-Item -ItemType Directory -Path $dir -Force | Out-Null
        }
    }

    $ResolvedSrc = (Resolve-Path -LiteralPath $BuiltBin).ProviderPath
    if (Test-Path -LiteralPath $BinaryDest -PathType Leaf) {
        $ResolvedDest = (Resolve-Path -LiteralPath $BinaryDest).ProviderPath
    } else {
        $ResolvedDest = [System.IO.Path]::GetFullPath($BinaryDest)
    }

    if (-not [string]::Equals($ResolvedSrc, $ResolvedDest, [System.StringComparison]::OrdinalIgnoreCase)) {
        $InFlightTempBinary = Join-Path $InstallDir ("restic-ops.exe.tmp." + [System.Guid]::NewGuid().ToString("N"))
        Copy-Item -LiteralPath $BuiltBin -Destination $InFlightTempBinary -Force
        Set-RestrictedFileAcl -Path $InFlightTempBinary -AllowUsersRead
        Assert-NotReparsePoint -Path $BinaryDest -ExpectedType File
        Move-Item -LiteralPath $InFlightTempBinary -Destination $BinaryDest -Force
        $InFlightTempBinary = $null
        Write-Host "Installed $BinaryDest."
    } else {
        Write-Host "Binary is already at $BinaryDest."
        # Restrict the binary itself so pre-existing files cannot retain loose write permissions.
        Set-RestrictedFileAcl -Path $BinaryDest -AllowUsersRead
    }

    # Allow standard users to read conf.d for restic-ops inspect. Restrict writes to SYSTEM and Administrators.
    Write-Host "Restricting NTFS permissions on $ConfDDir..."
    Set-RestrictedDirectoryAcl -Path $ConfDDir -AllowUsersRead -Recurse

    # Restrict secrets, logs, and locks to SYSTEM and Administrators only.
    foreach ($privDir in @($SecretsDir, $LogsDir, $LocksDir)) {
        Write-Host "Restricting NTFS permissions on $privDir..."
        Set-RestrictedDirectoryAcl -Path $privDir -Recurse
    }

    foreach ($sec in $SecretNames) {
        $secPath = Join-Path $SecretsDir $sec
        Assert-NotReparsePoint -Path $secPath -ExpectedType File
        if (-not (Test-Path -LiteralPath $secPath -PathType Leaf)) {
            New-Item -ItemType File -Path $secPath | Out-Null
            Write-Host "Created empty secret file: $secPath"
        }
    }

    Assert-NotReparsePoint -Path $ConfigFile -ExpectedType File
    if (-not (Test-Path -LiteralPath $ConfigFile -PathType Leaf)) {
        Write-Host "Generating starter configuration at $ConfigFile..."
        & $BinaryDest init-config --detect --template windows --config-dir $InstallDir --output $ConfigFile
        if ($LASTEXITCODE -ne 0) {
            throw "init-config failed with exit code $LASTEXITCODE."
        }
    } else {
        Write-Host "Keeping existing configuration at $ConfigFile."
    }

    Set-RestrictedFileAcl -Path $ConfigFile -AllowUsersRead

    if (Test-Path -LiteralPath $ResticBin -PathType Container) {
        throw "The restic binary path $ResticBin must be a file, not a directory."
    }
    if (-not (Test-Path -LiteralPath $ResticBin -PathType Leaf)) {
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
    if ($null -ne $InFlightTempBinary -and (Test-Path -LiteralPath $InFlightTempBinary -PathType Leaf)) {
        Remove-Item -LiteralPath $InFlightTempBinary -Force -ErrorAction SilentlyContinue
    }
    if ($null -ne $StagingDir -and (Test-Path -LiteralPath $StagingDir -PathType Container)) {
        Remove-Item -LiteralPath $StagingDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
