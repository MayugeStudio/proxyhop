<#
.SYNOPSIS
    Register proxyhop as a per-user scheduled task that starts at logon.

.DESCRIPTION
    Runs proxyhop with pythonw.exe so no console window appears, under the
    current user, with no elevation. Also offers to set HTTP_PROXY, HTTPS_PROXY
    and NO_PROXY for the user so that apps started from Explorer pick proxyhop
    up. Those values never need to change again: proxyhop decides where traffic
    goes, not the environment variables.

.PARAMETER Listen
    The address proxyhop listens on. Must match the config file.

.PARAMETER SetEnvironment
    Also write HTTP_PROXY / HTTPS_PROXY / NO_PROXY to the user environment.

.PARAMETER Uninstall
    Remove the task (and the environment variables, with -SetEnvironment).

.EXAMPLE
    .\install-task.ps1 -SetEnvironment

.EXAMPLE
    .\install-task.ps1 -Uninstall -SetEnvironment
#>
[CmdletBinding()]
param(
    [string]$Listen = "127.0.0.1:3128",
    [switch]$SetEnvironment,
    [switch]$Uninstall
)

$ErrorActionPreference = "Stop"
$TaskName = "proxyhop"
$EnvVars = @("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY")

function Get-Pythonw {
    $python = Get-Command pythonw -ErrorAction SilentlyContinue
    if ($python) { return $python.Source }
    $fallback = Get-Command python -ErrorAction SilentlyContinue
    if (-not $fallback) {
        throw "Neither pythonw nor python is on PATH. Install Python 3.11+ first."
    }
    $candidate = Join-Path (Split-Path $fallback.Source) "pythonw.exe"
    if (Test-Path $candidate) { return $candidate }
    Write-Warning "pythonw.exe not found; using python.exe, which shows a console window."
    return $fallback.Source
}

function Remove-ProxyhopTask {
    $existing = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if ($existing) {
        Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
        Write-Output "Removed scheduled task '$TaskName'."
    }
    else {
        Write-Output "No scheduled task named '$TaskName'."
    }
}

if ($Uninstall) {
    Remove-ProxyhopTask
    if ($SetEnvironment) {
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

$pythonw = Get-Pythonw
Write-Output "Using interpreter: $pythonw"

& $pythonw -c "import proxyhop" 2>$null
if ($LASTEXITCODE -ne 0) {
    throw "That interpreter cannot import proxyhop. Install it first: pip install --user proxyhop"
}

Remove-ProxyhopTask

$action = New-ScheduledTaskAction -Execute $pythonw -Argument "-m proxyhop run --quiet"
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$principal = New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType Interactive -RunLevel Limited
$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -StartWhenAvailable `
    -RestartCount 3 `
    -RestartInterval (New-TimeSpan -Minutes 1) `
    -ExecutionTimeLimit (New-TimeSpan -Seconds 0)

Register-ScheduledTask `
    -TaskName $TaskName `
    -Action $action `
    -Trigger $trigger `
    -Principal $principal `
    -Settings $settings `
    -Description "Local proxy that picks the right upstream for the current network." | Out-Null

Write-Output "Registered scheduled task '$TaskName' (starts at logon)."

Start-ScheduledTask -TaskName $TaskName
Write-Output "Started it now as well."

if ($SetEnvironment) {
    $url = "http://$Listen"
    [Environment]::SetEnvironmentVariable("HTTP_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("HTTPS_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("NO_PROXY", "localhost,127.0.0.1,::1,.local", "User")
    Write-Output "Set HTTP_PROXY, HTTPS_PROXY and NO_PROXY for your user to $url."
    Write-Output "Sign out and back in so Explorer-launched apps inherit them."
}

Write-Output ""
Write-Output "Check it with:  proxyhop status"