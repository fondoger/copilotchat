#requires -Version 7.0
param(
    [Parameter(Mandatory)][string]$Tag,
    [switch]$CreateTag,
    [string[]]$Targets = @(),
    [switch]$Append
)
. (Join-Path $PSScriptRoot 'release-common.ps1')
Push-Location (Split-Path -Parent $PSScriptRoot)
try {
    # A manual retry may run repaired publishing scripts from a newer commit.
    # Package names and versions always come from the immutable release tag.
    $config = Get-ReleaseConfig -ExpectedTag $Tag -FromTag
    $tagCommit = Resolve-ReleaseTagCommit $Tag
    if (-not $env:GITHUB_REPOSITORY) { throw 'Publishing requires the GitHub Actions repository context.' }
    $repository = $env:GITHUB_REPOSITORY
    $dev = $config.version -match '-dev\.'
    $expected = @(Get-ReleaseAssetNames -Version $config.version -Config $config -Targets $Targets | Sort-Object)
    $actual = @(Get-ChildItem -LiteralPath release -File | Where-Object Name -ne 'SHA256SUMS.txt' | ForEach-Object Name | Sort-Object)
    if (Compare-Object $expected $actual) {
        throw "Refusing an incomplete release. Expected: $($expected -join ', '). Found: $($actual -join ', ')."
    }
    $updateTargets = @($Targets | ForEach-Object { $_.Replace('/', '-') })
    $updateAssets = @(Get-ReleaseUpdateAssets -Config $config -Targets $updateTargets)
    $updateReleaseNotes = ''
    if ($updateAssets.Count -gt 0) {
        if ($config.updates.github -cne $repository) { throw 'The update repository does not match the release repository.' }
        Assert-ReleaseUpdateArtifacts -Config $config -Directory (Join-Path (Get-Location) 'release') -Targets $updateTargets
        $firstManifest = Get-Content -LiteralPath (Join-Path 'release' $updateAssets[0].Manifest) -Raw | ConvertFrom-Json
        $manifestNotes = $firstManifest.PSObject.Properties['notes']
        if ($manifestNotes -and $manifestNotes.Value -is [string]) { $updateReleaseNotes = $manifestNotes.Value.Trim() }
    }
    $hashes = @{}
    $sizes = @{}
    foreach ($name in $expected) {
        $file = Join-Path release $name
        $hashes[$name] = (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash.ToLowerInvariant()
        $sizes[$name] = (Get-Item -LiteralPath $file).Length
        if ($sizes[$name] -le 0) { throw "Empty release asset: $name" }
    }

    # Fetch release metadata before creating anything: network/auth failures
    # must not be mistaken for an absent release. Listing includes drafts.
    $existing = Get-GitHubRelease $repository $Tag
    if ($Append) {
        if (-not $existing) {
            throw "Release $Tag does not exist; cannot append assets."
        }
        if ($existing.target_commitish -cne $tagCommit -or $existing.tag_name -cne $Tag) {
            throw 'The release has a different tag or targets a different commit; inspect it before retrying.'
        }
    } else {
        if ($existing -and -not $existing.draft) {
            throw "Release $Tag is already public. Published releases are not overwritten."
        }
    }

    $checksumMap = @{}
    if ($Append -and $existing.assets -and (@($existing.assets | Where-Object { $_.name -ceq 'SHA256SUMS.txt' }).Count -gt 0)) {
        $existingDir = Join-Path (Get-Location) 'dist/existing-checksums'
        New-Item -ItemType Directory -Path $existingDir -Force | Out-Null
        Invoke-CheckedCommand -Command gh -Arguments @('release', 'download', $Tag, '--repo', $repository, '--pattern', 'SHA256SUMS.txt', '--dir', $existingDir, '--clobber')
        foreach ($line in Get-Content -LiteralPath (Join-Path $existingDir 'SHA256SUMS.txt')) {
            if ($line -cmatch '^([0-9a-f]{64})  (.+)$') {
                $checksumMap[$Matches[2]] = $Matches[1]
            }
        }
    }
    foreach ($name in $expected) {
        $checksumMap[$name] = $hashes[$name]
    }
    $checksumLines = @($checksumMap.Keys | Sort-Object | ForEach-Object { "$($checksumMap[$_])  $_" })
    [IO.File]::WriteAllLines((Join-Path (Get-Location) 'release/SHA256SUMS.txt'), $checksumLines, [Text.UTF8Encoding]::new($false))
    $names = @($expected) + 'SHA256SUMS.txt'
    $hashes['SHA256SUMS.txt'] = (Get-FileHash -LiteralPath 'release/SHA256SUMS.txt').Hash.ToLowerInvariant()
    $sizes['SHA256SUMS.txt'] = (Get-Item -LiteralPath 'release/SHA256SUMS.txt').Length

    if (-not $Append) {
        New-Item -ItemType Directory -Path dist -Force | Out-Null
        $notesPath = Join-Path (Get-Location) 'dist/release-notes.md'
        $rows = foreach ($platform in Get-ReleasePlatforms $config.version) {
            $os = if ($platform.platform.StartsWith('windows/')) { 'Windows' } else { 'macOS 12+' }
            $architecture = if ($platform.platform.EndsWith('/amd64')) { 'Intel/AMD x64' } else { 'ARM64' }
            $stem = "copilotchat-$($config.version)-$($platform.id)"
            $installer = if ($os -eq 'Windows') { "$stem-setup.exe" } else { "$stem.dmg" }
            "| $os | $architecture | ``$installer`` or ``$stem.zip`` |"
        }
        $notes = @"
Copilot Chat $Tag is a native Go/MyGo desktop client for GitHub Copilot, web chat, and installed providers.

| Platform | Architecture | Downloads |
| --- | --- | --- |
$($rows -join "`n")

Windows packages are unsigned. macOS apps are ad-hoc signed, without Developer ID signing or notarization. Operating-system security prompts may require explicit approval. See the [build documentation](https://github.com/fondoger/copilotchat/blob/main/docs/building.md) for platform requirements. Verify downloads against ``SHA256SUMS.txt``. All packages include third-party license texts.
"@
        if ($updateReleaseNotes) {
            $notes += "`n## Changes`n`n$updateReleaseNotes`n"
        }
        if ($updateAssets.Count -gt 0) {
            $notes += "`nThe ``update-*.json`` manifests and signed ``.tar.gz`` archives support in-app updates. Their Ed25519 signatures are verified against the public key built into the app; this is separate from operating-system code signing.`n"
        }
        [IO.File]::WriteAllText($notesPath, $notes, [Text.UTF8Encoding]::new($false))
        if (-not $existing) {
            # Keep the former --verify-tag behavior: never let release creation
            # manufacture a missing remote tag. The local tag was resolved above.
            if ($CreateTag) { Ensure-RemoteReleaseTag -Repository $repository -Tag $Tag }
            Invoke-CheckedCommand -Command gh -Arguments @('api', "repos/$repository/git/ref/tags/$Tag", '--silent')
            $requestPath = Join-Path (Get-Location) 'dist/create-release.json'
            $request = @{
                tag_name = $Tag
                target_commitish = $tagCommit
                name = "Copilot Chat $Tag"
                body = $notes
                draft = $true
                prerelease = [bool]$dev
                generate_release_notes = $true
            } | ConvertTo-Json -Depth 5
            [IO.File]::WriteAllText($requestPath, $request, [Text.UTF8Encoding]::new($false))
            # A freshly created draft can be absent from release listings briefly.
            # The POST response already contains the authoritative numeric REST ID.
            $createdJSON = & gh api --method POST "repos/$repository/releases" --input $requestPath
            if ($LASTEXITCODE -ne 0) { throw 'Could not create the draft release.' }
            $existing = $createdJSON | ConvertFrom-Json
        }
        if (-not $existing.draft -or $existing.target_commitish -cne $tagCommit -or $existing.tag_name -cne $Tag) {
            throw 'The draft has a different tag or targets a different commit; inspect it before retrying.'
        }
    }
    $releaseID = 0L
    if (-not [long]::TryParse([string]$existing.id, [ref]$releaseID) -or $releaseID -le 0) {
        throw 'The release did not provide a valid numeric REST release ID.'
    }
    $paths = @($names | ForEach-Object { Join-Path release $_ })
    Invoke-CheckedCommand -Command gh -Arguments (@('release', 'upload', $Tag, '--repo', $repository, '--clobber') + $paths)

    $metadataJSON = & gh api "repos/$repository/releases/$releaseID"
    if ($LASTEXITCODE -ne 0) { throw 'Could not verify the uploaded release.' }
    $metadata = $metadataJSON | ConvertFrom-Json
    if ($metadata.tag_name -cne $Tag -or $metadata.target_commitish -cne $tagCommit) {
        throw 'The release tag or target changed before asset verification.'
    }
    if (-not $Append) {
        if (-not $metadata.draft) {
            throw 'The draft state changed before asset verification.'
        }
        if (Compare-Object @($names | Sort-Object) @($metadata.assets | ForEach-Object name | Sort-Object)) {
            throw 'The draft does not contain exactly the required packages, update assets, and checksum file.'
        }
    }
    $assetsByName = @{}
    foreach ($asset in $metadata.assets) {
        $assetsByName[$asset.name] = $asset
    }
    foreach ($name in $names) {
        $asset = $assetsByName[$name]
        if (-not $asset -or $asset.state -ne 'uploaded' -or $asset.size -ne $sizes[$name]) {
            throw "Upload verification failed for $name."
        }
        # GitHub currently returns an SHA-256 digest on uploaded assets.
        # If an API deployment omits it, verify the bytes via a download.
        $digest = $asset.PSObject.Properties['digest']
        if ($digest -and $digest.Value) {
            if ($digest.Value -cne "sha256:$($hashes[$name])") { throw "Upload digest differs for $name." }
        } else {
            $verificationDir = Join-Path (Get-Location) 'dist/verify-release'
            New-Item -ItemType Directory -Path $verificationDir -Force | Out-Null
            Invoke-CheckedCommand -Command gh -Arguments @('release', 'download', $Tag, '--repo', $repository, '--pattern', $name, '--dir', $verificationDir, '--clobber')
            if ((Get-FileHash -LiteralPath (Join-Path $verificationDir $name)).Hash.ToLowerInvariant() -cne $hashes[$name]) {
                throw "Downloaded asset differs for $name."
            }
        }
    }
    if (-not $Append) {
        # This is the only public-state transition. Any earlier failure leaves a
        # recoverable draft, never a public release with unverified assets.
        $publish = @('release', 'edit', $Tag, '--repo', $repository, '--draft=false')
        if ($dev) { $publish += @('--prerelease', '--latest=false') } else { $publish += '--latest' }
        Invoke-CheckedCommand -Command gh -Arguments $publish
    }
} finally { Pop-Location }
