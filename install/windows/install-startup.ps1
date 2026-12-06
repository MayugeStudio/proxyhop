<#
.SYNOPSIS
    Build the Go proxyhop and start it at logon via a Startup-folder shortcut.

.DESCRIPTION
    Builds two binaries into -BinDir:
      proxyhop.exe   console build, for probe / status / init in a terminal
      proxyhopw.exe  windowless build (-H=windowsgui), for the shortcut

    The shortcut runs proxyhopw.exe with --log-file, because a windowless
    process has no stderr: without a log file, a failure at logon is silent.

    Replaces the Python version's shortcut (same name) and stops a running
    Python proxyhop, so the two never fight over the port.

    Adds -BinDir to your user PATH, so `proxyhop init`, `proxyhop probe` and
    `proxyhop status` work from any new terminal.

    Also sets HTTP_PROXY, HTTPS_PROXY and NO_PROXY for your user unless
    -NoEnvironment is given. Sign out and back in afterwards once.

.EXAMPLE
    .\install\windows\install-startup.ps1

.EXAMPLE
    .\install\windows\install-startup.ps1 -Uninstall
#>
[CmdletBinding()]
param(
    [string]$Listen = "127.0.0.1:3128",
    [string]$Config = (Join-Path $env:APPDATA "proxyhop\proxyhop.toml"),
    [string]$BinDir = (Join-Path $env:LOCALAPPDATA "Programs\proxyhop"),
    [string]$LogFile = (Join-Path $env:LOCALAPPDATA "proxyhop\proxyhop.log"),
    [switch]$NoEnvironment,
    [switch]$NoStart,
    [switch]$Uninstall
)

$ErrorActionPreference = "Stop"
$EnvVars = @("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY")
$ShortcutPath = Join-Path ([Environment]::GetFolderPath("Startup")) "proxyhop.lnk"
$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
$Console = Join-Path $BinDir "proxyhop.exe"
$Windowless = Join-Path $BinDir "proxyhopw.exe"

function Stop-Proxyhop {
    $running = Get-CimInstance Win32_Process |
        Where-Object {
            $_.Name -eq "proxyhopw.exe" -or $_.Name -eq "proxyhop.exe" -or
            ($_.Name -match "^pythonw?\.exe$" -and $_.CommandLine -match "-m\s+proxyhop\s+run")
        } |
        Where-Object { $_.CommandLine -match "\srun(\s|$)" }
    foreach ($p in $running) {
        Write-Output "Stopping $($p.Name) (pid $($p.ProcessId))."
        try { Stop-Process -Id $p.ProcessId -Force -ErrorAction Stop } catch {}
    }
    if ($running) { Start-Sleep -Milliseconds 500 }
}

# The user PATH is edited through the registry rather than
# [Environment]::SetEnvironmentVariable, which would expand entries such as
# %USERPROFILE%\bin and store them as plain strings.
function Get-UserPathEntries {
    $key = Get-Item "HKCU:\Environment"
    $raw = $key.GetValue("Path", "", [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    return @($raw -split ";" | Where-Object { $_ -ne "" })
}

function Set-UserPathEntries([string[]]$Entries) {
    $key = Get-Item "HKCU:\Environment"
    $kind = if ($key.GetValueNames() -contains "Path") { $key.GetValueKind("Path") } else { "ExpandString" }
    Set-ItemProperty "HKCU:\Environment" -Name Path -Value ($Entries -join ";") -Type $kind
    # Tell Explorer the environment changed, so new terminals see it.
    if (-not ("ProxyhopNative" -as [type])) {
        Add-Type -Name ProxyhopNative -Namespace "" -MemberDefinition @'
[DllImport("user32.dll", CharSet = CharSet.Auto, SetLastError = true)]
public static extern IntPtr SendMessageTimeout(IntPtr hWnd, uint Msg, UIntPtr wParam,
    string lParam, uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);
'@
    }
    $result = [UIntPtr]::Zero
    [void][ProxyhopNative]::SendMessageTimeout([IntPtr]0xffff, 0x1A, [UIntPtr]::Zero,
        "Environment", 2, 5000, [ref]$result)
}

function Test-SameDir([string]$A, [string]$B) {
    $a = [Environment]::ExpandEnvironmentVariables($A).TrimEnd("\")
    $b = [Environment]::ExpandEnvironmentVariables($B).TrimEnd("\")
    return $a -ieq $b
}

function Add-ToUserPath([string]$Dir) {
    $entries = Get-UserPathEntries
    if ($entries | Where-Object { Test-SameDir $_ $Dir }) { return }
    Set-UserPathEntries ($entries + $Dir)
    Write-Output "Added $Dir to your user PATH (new terminals will see it)."
}

function Remove-FromUserPath([string]$Dir) {
    $entries = Get-UserPathEntries
    $kept = @($entries | Where-Object { -not (Test-SameDir $_ $Dir) })
    if ($kept.Count -eq $entries.Count) { return }
    Set-UserPathEntries $kept
    Write-Output "Removed $Dir from your user PATH."
}

if ($Uninstall) {
    Stop-Proxyhop
    if (Test-Path $ShortcutPath) { Remove-Item $ShortcutPath; Write-Output "Removed $ShortcutPath." }
    if (Test-Path $BinDir) { Remove-Item -Recurse $BinDir; Write-Output "Removed $BinDir." }
    Remove-FromUserPath $BinDir
    if (-not $NoEnvironment) {
        foreach ($name in $EnvVars) {
            if ($null -ne [Environment]::GetEnvironmentVariable($name, "User")) {
                [Environment]::SetEnvironmentVariable($name, $null, "User")
                Write-Output "Cleared user environment variable $name."
            }
        }
        Write-Output "Sign out and back in for apps to stop seeing the old values."
    }
    return
}

if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
    throw "go is not on PATH. Install Go first: https://go.dev/dl/"
}

# go may need to download modules. If HTTPS_PROXY points at a proxyhop that
# is not running (the very situation this script often fixes), every download
# fails, so clear the proxy for this build only when nothing is listening.
$proxyUp = $false
try {
    $h, $p = $Listen -split ":(?=\d+$)"
    $c = New-Object Net.Sockets.TcpClient
    $proxyUp = $c.ConnectAsync($h.Trim("[]"), [int]$p).Wait(500)
    $c.Dispose()
} catch {}
if (-not $proxyUp) {
    foreach ($name in $EnvVars + @("http_proxy", "https_proxy")) {
        Remove-Item "Env:$name" -ErrorAction SilentlyContinue
    }
}

Stop-Proxyhop   # binaries in use cannot be overwritten
New-Item -ItemType Directory -Force $BinDir | Out-Null
Push-Location $RepoRoot
try {
    & go build -o $Console ./cmd/proxyhop
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
    & go build -ldflags "-H=windowsgui" -o $Windowless ./cmd/proxyhop
    if ($LASTEXITCODE -ne 0) { throw "go build (windowless) failed" }
}
finally { Pop-Location }
Write-Output "Built $Console and $Windowless."
Add-ToUserPath $BinDir
$env:Path = "$env:Path;$BinDir"

if (-not (Test-Path $Config)) {
    Write-Warning "No config file at $Config; proxyhop will run with everything direct."
    Write-Warning "In a new terminal: proxyhop init, edit it, proxyhop probe, then restart proxyhop."
}

$arguments = "run --quiet --config `"$Config`" --listen $Listen --log-file `"$LogFile`""
$shell = New-Object -ComObject WScript.Shell
$shortcut = $shell.CreateShortcut($ShortcutPath)
$shortcut.TargetPath = $Windowless
$shortcut.Arguments = $arguments
$shortcut.WorkingDirectory = $BinDir
$shortcut.Description = "Local proxy that picks the right upstream for the current network."
$shortcut.Save()
Write-Output "Installed $ShortcutPath."

if (-not $NoStart) {
    Start-Process -FilePath $Windowless -ArgumentList $arguments | Out-Null
    $answered = $false
    $deadline = (Get-Date).AddSeconds(10)
    while ((Get-Date) -lt $deadline) {
        $status = & $Console status --listen $Listen 2>$null
        if ($LASTEXITCODE -eq 0) {
            $answered = $true
            Write-Output ""
            Write-Output "proxyhop is answering on ${Listen}:"
            $status | Write-Output
            break
        }
        Start-Sleep -Milliseconds 300
    }
    if (-not $answered) {
        Write-Warning "proxyhop did not answer on $Listen within 10s. Its log:"
        if (Test-Path $LogFile) { Get-Content $LogFile -Tail 20 | Write-Warning }
    }
}

if (-not $NoEnvironment) {
    $url = "http://$Listen"
    [Environment]::SetEnvironmentVariable("HTTP_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("HTTPS_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("NO_PROXY", "localhost,127.0.0.1,::1,.local", "User")
    Write-Output ""
    Write-Output "Set HTTP_PROXY, HTTPS_PROXY and NO_PROXY for your user to $url."
    Write-Output "Sign out and back in so apps launched from Explorer inherit them."
}
