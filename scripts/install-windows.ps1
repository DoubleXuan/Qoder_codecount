param(
    [string]$ServerUrl = "http://codecount.internal:9090",
    [string]$ApiToken = "REPLACE_WITH_YOUR_API_TOKEN",
    [string]$EmployeeId = ""
)

$ErrorActionPreference = "Stop"

# ==========================================================
# 管理员分发前可直接修改上面 param 中的默认 ServerUrl 和 ApiToken
# ==========================================================

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$BinSrc = Join-Path $ScriptDir "client\qoder-codecount-windows-amd64.exe"
$VsixSrc = Join-Path $ScriptDir "ide-extension\qoder-codecount-ide.vsix"

if (!(Test-Path $BinSrc)) {
    Write-Error "找不到客户端二进制: $BinSrc"
    exit 1
}

# 安装到当前用户固定目录（无需管理员权限）
$InstallDir = Join-Path $env:LOCALAPPDATA "qoder-codecount"
New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null

$ExeDst = Join-Path $InstallDir "qoder-codecount.exe"
Copy-Item -Force $BinSrc $ExeDst

if (Test-Path $VsixSrc) {
    Copy-Item -Force $VsixSrc (Join-Path $InstallDir "qoder-codecount-ide.vsix")
}

# 自动加入当前用户 PATH（供 IDE 补全扩展调用）
$UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
if ($null -eq $UserPath) { $UserPath = "" }
if ($UserPath -notlike "*$InstallDir*") {
    $NewPath = if ($UserPath) { "$UserPath;$InstallDir" } else { $InstallDir }
    [Environment]::SetEnvironmentVariable("Path", $NewPath, "User")
    $env:Path = "$env:Path;$InstallDir"
    Write-Host "[OK] 已将 $InstallDir 加入用户环境变量 PATH"
}

$ArgsList = @("install", "--server", $ServerUrl)
if ($ApiToken) { $ArgsList += @("--token", $ApiToken) }
if ($EmployeeId) { $ArgsList += @("--employee-id", $EmployeeId) }
if (Test-Path (Join-Path $InstallDir "qoder-codecount-ide.vsix")) {
    $ArgsList += @("--vsix", (Join-Path $InstallDir "qoder-codecount-ide.vsix"))
}

& $ExeDst @ArgsList
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host ""
& $ExeDst doctor
Write-Host ""
Write-Host "=========================================================="
Write-Host "安装完成！重要提示："
Write-Host "1. 如果 Qoder IDE 当前正在运行，请【重启一次 Qoder IDE】以加载新的 Hooks 配置！"
Write-Host "2. 如上方提示 IDE .vsix 未检测到，请在 Qoder IDE 扩展面板选择 '从 VSIX 安装'："
Write-Host "   $(Join-Path $InstallDir 'qoder-codecount-ide.vsix')"
Write-Host "3. 随时可执行 'qoder-codecount doctor' 自检钩子触发记录。"
Write-Host "=========================================================="
