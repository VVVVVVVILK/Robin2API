[CmdletBinding()]
param(
    [switch]$Baseline,
    [switch]$Live,
    [switch]$RequireWired,
    [string]$Go = $(if ($env:ROBIN_GO) { $env:ROBIN_GO } else { "go" })
)

$ErrorActionPreference = "Stop"
$Root = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
Push-Location $Root
try {
    Write-Host "[acceptance] 运行当前可执行的矩阵、harness、真实旧即时清理和资源比较器测试。"
    & $Go test -count=1 -v ./tests/acceptance/...
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

    if ($Baseline) {
        Write-Host "[acceptance] 运行统一基线全量测试；构建成功不计行为验收。"
        & $Go test -count=1 -timeout=120s ./...
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
        & $Go vet ./...
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    }

    if ($Live) {
        if ($RequireWired) { $env:ROBIN_ACCEPTANCE_REQUIRE_WIRED = "1" }
        Write-Host "[acceptance] 运行集成 scaffold。SKIP/BLOCKED 不是通过；-RequireWired 会将未接线缺口置为失败。"
        & $Go test -count=1 -v -tags=acceptance ./tests/acceptance
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    }

    Write-Host "[acceptance] Windows 仅声明功能检查；未执行或声明 Linux ARM64/256MiB 压测。"
}
finally {
    Pop-Location
}
