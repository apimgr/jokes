#===============================================================================
# Windows Installation Script
# Run as Administrator
#===============================================================================
# @@License          :  MIT

#Requires -RunAsAdministrator

$ErrorActionPreference = "Stop"

function Get-IdeaValue([string]$Key) {
    $match = Select-String -Path (Join-Path $ProjectRoot "IDEA.md") -Pattern "^$([regex]::Escape($Key)):\s*(.*)$" -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($match) { return $match.Matches[0].Groups[1].Value.Trim() }
    return ""
}

$ProjectRoot = Split-Path -Parent $PSScriptRoot
$RemoteUrl = git -C $ProjectRoot remote get-url origin 2>$null
$RemoteName = if ($RemoteUrl) { [IO.Path]::GetFileNameWithoutExtension(($RemoteUrl -split '[:/]')[-1]) } else { "" }
$RemoteOrg = if ($RemoteUrl -match '[:/]([^/:]+)/[^/:]+$') { $Matches[1] } else { "" }
$ProjectName = Get-IdeaValue "project_name"
if (-not $ProjectName) { $ProjectName = if ($RemoteName) { $RemoteName } else { Split-Path -Leaf $ProjectRoot } }
$ProjectOrg = Get-IdeaValue "project_org"
if (-not $ProjectOrg) { $ProjectOrg = if ($RemoteOrg) { $RemoteOrg } else { Split-Path -Leaf (Split-Path -Parent $ProjectRoot) } }
$InternalName = Get-IdeaValue "internal_name"
if (-not $InternalName) { $InternalName = $ProjectName }
$InternalOrg = Get-IdeaValue "internal_org"
if (-not $InternalOrg) { $InternalOrg = $ProjectOrg }
$BinaryName = "$InternalName.exe"
$BuildBinaryName = "$ProjectName.exe"
$AppName = Get-IdeaValue "app_name"
if (-not $AppName) { $AppName = $ProjectName }
$ServiceName = $InternalName
$InstallDir = Join-Path (Join-Path "C:\Program Files" $InternalOrg) $InternalName
$AppDataDir = Join-Path (Join-Path "C:\ProgramData" $InternalOrg) $InternalName
$DataDir = "$AppDataDir\data"
$LogDir = "$AppDataDir\logs"

# Check if running as Administrator
function Test-Administrator {
    $currentUser = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    return $currentUser.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

if (-not (Test-Administrator)) {
    Write-Host "❌ This script must be run as Administrator" -ForegroundColor Red
    exit 1
}

# Create directories
function Create-Directories {
    Write-Host "→ Creating directories..." -ForegroundColor Green

    New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
    New-Item -ItemType Directory -Force -Path $AppDataDir | Out-Null
    New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
    New-Item -ItemType Directory -Force -Path $LogDir | Out-Null
}

# Install binary
function Install-Binary {
    Write-Host "→ Installing binary..." -ForegroundColor Green

    $BinaryPath = $null
    $Architecture = if ($env:PROCESSOR_ARCHITECTURE -eq "ARM64") { "arm64" } else { "amd64" }
    $TempRoot = if ($env:TMPDIR) { $env:TMPDIR } else { Join-Path $HOME ".local\tmp" }
    $ProjectTmpDir = if ($env:PROJECT_TMP_DIR) { $env:PROJECT_TMP_DIR } else { Join-Path (Join-Path $TempRoot $ProjectOrg) $InternalName }
    $BinaryDir = Join-Path $ProjectTmpDir "go\bin"
    $PlatformBinary = Join-Path $BinaryDir "$ProjectName-windows-$Architecture.exe"
    $BuiltBinary = Join-Path $BinaryDir $BuildBinaryName
    if (Test-Path $BuiltBinary) {
        $BinaryPath = $BuiltBinary
    }
    elseif (Test-Path $PlatformBinary) {
        $BinaryPath = $PlatformBinary
    }
    elseif (Test-Path (Join-Path $ProjectRoot $BuildBinaryName)) {
        $BinaryPath = Join-Path $ProjectRoot $BuildBinaryName
    }
    else {
        Write-Host "❌ Binary not found" -ForegroundColor Red
        exit 1
    }

    Copy-Item -Path $BinaryPath -Destination "$InstallDir\$BinaryName" -Force
}

# Install data files
function Install-Data {
    Write-Host "→ Installing data files..." -ForegroundColor Green

    $SourceData = Join-Path $ProjectRoot "src\data"
    if (Test-Path $SourceData) {
        Copy-Item -Path (Join-Path $SourceData "*") -Destination $DataDir -Recurse -Force
    }
}

# Create Windows Service
function Create-Service {
    Write-Host "→ Creating Windows Service..." -ForegroundColor Green

    # Stop and remove existing service if it exists
    $existingService = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($existingService) {
        Stop-Service -Name $ServiceName -Force
        sc.exe delete $ServiceName | Out-Null
        Start-Sleep -Seconds 2
    }

    # Create new service
    & "$InstallDir\$BinaryName" --service --install
    if ($LASTEXITCODE -ne 0) {
        throw "Service installation failed with exit code $LASTEXITCODE"
    }
}

# Create firewall rule
function Create-FirewallRule {
    Write-Host "→ Creating firewall rule..." -ForegroundColor Green

    $ruleName = $AppName
    $existingRule = Get-NetFirewallRule -DisplayName $ruleName -ErrorAction SilentlyContinue

    if ($existingRule) {
        Remove-NetFirewallRule -DisplayName $ruleName
    }

    New-NetFirewallRule -DisplayName $ruleName `
        -Direction Inbound `
        -Program "$InstallDir\$BinaryName" `
        -Action Allow `
        -Profile Any `
        -Enabled True | Out-Null
}

# Main installation
function Main {
    Write-Host "$AppName Installer for Windows" -ForegroundColor Cyan
    Write-Host "===================================`n" -ForegroundColor Cyan

    Create-Directories
    Install-Binary
    Install-Data
    Create-Service
    Create-FirewallRule

    Write-Host "`n✅ Installation complete!" -ForegroundColor Green
    Write-Host "`nService commands:" -ForegroundColor Yellow
    Write-Host "  Status:  Get-Service -Name $ServiceName"
    Write-Host "  Stop:    Stop-Service -Name $ServiceName"
    Write-Host "  Start:   Start-Service -Name $ServiceName"
    Write-Host "  Restart: Restart-Service -Name $ServiceName"
    Write-Host "  Logs:    Get-Content `"$LogDir\server.log`" -Wait"
    Write-Host "`nConfiguration: $AppDataDir\server.yml" -ForegroundColor Yellow
}

Main
