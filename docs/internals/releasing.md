# Release Process

DittoFS uses [Semantic Versioning](https://semver.org/) and automated releases via GoReleaser.

## Branches, releases and hotfixes

The branching strategy, the release steps and the hotfix steps are in
[contributing.md, "Branches and releases"](contributing.md#branches-and-releases). In short:

- **`develop`** is the one development branch; every pull request targets it.
- **`main`** holds final releases only. `scripts/release.sh X.Y.Z`, on an up-to-date
  `develop`, bumps `flake.nix`, makes the signed release commit and tag, fast-forwards `main`
  and pushes the tag. An rc is tagged on `develop` alone.
- **A hotfix** of the newest release goes through `scripts/hotfix.sh [--ours] X.Y.Z` on a
  `hotfix/X.Y.Z` branch cut from its tag, once a pull request of it into `main` is approved
  and green. It tags on `main` and merges `main` back into `develop`.

Never tag by hand, and never merge `develop` into `main`: `main` only fast-forwards.

The tag push runs `.github/workflows/release.yml`, which:

- refuses the tag, before any other job starts, unless it is a final `vX.Y.Z` on a commit
  `main` holds or an rc `vX.Y.Z-rcN` on one `develop` holds (`scripts/release-on-branch.sh`),
  when the tagged commit carries that check;
- tests the tree in a job that holds no secret;
- builds binaries for Linux, macOS and Windows (amd64, arm64, arm), with checksums signed by
  Sigstore cosign (keyless OIDC);
- creates the GitHub Release, with the version's CHANGELOG.md section in its notes;
- builds multi-arch Docker images via `dockers_v2` (amd64 + arm64);
- publishes the Homebrew casks, the Scoop manifests, the APT and YUM repositories and the S3
  `latest` marker, and moves Docker `:latest`, only when the tag is the highest final version
  (`scripts/release-latest.sh`); the versioned artifacts always publish;
- checks that every uploaded artifact is publicly readable.

Verify the result at https://github.com/cubbit/dittofs/releases.

## Versioning

- `v0.x.y` - Pre-1.0 experimental (x = minor features, y = patches, breaking changes allowed)
- `v1.0.0` - First stable release
- `v1.x.0` - Minor version (new features, backward compatible)
- `v1.x.y` - Patch version (bug fixes only)
- `v2.0.0` - Major version (breaking changes)
- `v1.2.3-rc1` - Release candidate (auto-marked as a pre-release on GitHub)

## Testing Locally

```bash
goreleaser release --snapshot --clean
ls -la dist/
```

## Verifying Signatures

Release checksums are signed with [Sigstore cosign](https://docs.sigstore.dev/) using keyless OIDC via GitHub Actions:

```bash
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/cubbit/dittofs/\.github/workflows/release\.yml@refs/tags/' \
  checksums.txt
```

## Homebrew Tap

Releases automatically publish Homebrew casks to [`cubbit/homebrew-tap`](https://github.com/cubbit/homebrew-tap). Users can install via:

```bash
brew tap cubbit/tap
brew install cubbit/tap/dfs      # Server daemon
brew install cubbit/tap/dfsctl   # Client CLI
```

### How It Works

GoReleaser's `homebrew_casks` section generates cask files and pushes them to the tap repository when the tag is the highest final version: its `skip_upload` reads release.yml's `IS_LATEST`, so an rc or a lower tag pushed out of order is not published to the tap.

Each cask:
- Downloads the correct archive for the user's OS/architecture
- Installs the binary to `$(brew --prefix)/bin`

### Prerequisites

1. **Tap repository**: `cubbit/homebrew-tap` must exist on GitHub with a `Casks/` directory
2. **Personal Access Token**: A fine-grained token scoped to `cubbit/homebrew-tap` with Contents read+write permission, stored as `HOMEBREW_TAP_TOKEN` in the `cubbit/dittofs` repository secrets

### Local Testing

Test the full release pipeline locally with `--snapshot` (does not publish anything):

```bash
# Set a dummy token for local testing
export HOMEBREW_TAP_TOKEN=dummy

goreleaser release --snapshot --clean

# Verify archives
ls dist/dfs_*
ls dist/dfsctl_*
```

### Token Rotation

If the `HOMEBREW_TAP_TOKEN` needs to be rotated:

1. Create a new fine-grained PAT at https://github.com/settings/tokens scoped to `cubbit/homebrew-tap` (Contents: read+write)
2. Update the `HOMEBREW_TAP_TOKEN` secret in `cubbit/dittofs` repository settings
3. The old token is invalidated automatically when the new PAT is created with the same name

## Scoop Bucket (Windows)

Releases automatically publish Scoop manifests to [`cubbit/scoop-bucket`](https://github.com/cubbit/scoop-bucket). Users can install via:

```powershell
scoop bucket add dittofs https://github.com/cubbit/scoop-bucket
scoop install dfs       # Server daemon
scoop install dfsctl    # Client CLI
```

### How It Works

GoReleaser's `scoops` section generates JSON manifest files and pushes them to the bucket repository when the tag is the highest final version, gated by `IS_LATEST` as the casks are.

### Prerequisites

1. **Bucket repository**: `cubbit/scoop-bucket` must exist on GitHub
2. **Personal Access Token**: A fine-grained token scoped to `cubbit/scoop-bucket` with Contents read+write permission, stored as `SCOOP_BUCKET_TOKEN` in the `cubbit/dittofs` repository secrets

### Local Testing

```bash
# Set a dummy token for local testing
export SCOOP_BUCKET_TOKEN=dummy

goreleaser release --snapshot --clean

# Verify generated manifests
cat dist/scoop/dfs.json
cat dist/scoop/dfsctl.json
```

### Token Rotation

If the `SCOOP_BUCKET_TOKEN` needs to be rotated:

1. Create a new fine-grained PAT at https://github.com/settings/tokens scoped to `cubbit/scoop-bucket` (Contents: read+write)
2. Update the `SCOOP_BUCKET_TOKEN` secret in `cubbit/dittofs` repository settings
3. The old token is invalidated automatically when the new PAT is created with the same name

## Delete a Tag

```bash
git tag -d v0.1.0
git push --delete origin v0.1.0
# Delete GitHub release manually from web UI
```
