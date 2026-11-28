# Releases

Native CGO archives target `linux/amd64`, `linux/arm64`, `darwin/arm64`
and `windows/amd64`. Each contains the executable, `config.yaml`, README,
Apache 2.0 license, notices and required source files. Each archive has an
SPDX SBOM. A SHA-256 manifest covers the release assets.

## Download and verify

Choose a tag from the [release page](https://github.com/CtrlSpice/bargeboard/releases). On Windows, use Git Bash with `gh` for verification.
In an empty directory, replace the example tag and run:

```sh
tag=v1.2.3
repo=CtrlSpice/bargeboard
gh release download "$tag" --repo "$repo"
gh release verify "$tag" --repo "$repo"
for asset in checksums.txt bargeboard_*
do
  gh release verify-asset "$tag" "$asset" --repo "$repo" || exit 1
done
sha256sum --check checksums.txt
```

On macOS, use `shasum -a 256 --check checksums.txt` if `sha256sum` is
unavailable. After verification, extract the archive for your platform.
For Linux amd64:

```sh
tar -xzf "bargeboard_${tag#v}_linux_amd64.tar.gz"
cd "bargeboard_${tag#v}_linux_amd64"
./bargeboard --config config.yaml
```

On Windows, extract the ZIP and run `.\bargeboard.exe --config config.yaml`
from its directory.

## Packaging and notices

CI verifies the pinned Go 1.27.4 toolchain, Syft, GoReleaser Pro and
actionlint against repository SHA-256 digests before extraction or execution.
Native jobs build twice with separate source and Go cache directories.
After environment approval, GoReleaser packages both sets without uploading them.
The workflow compares archives, SBOMs and checksum manifests
before upload and verifies the uploaded draft before publication.

The [artifact verifier](../scripts/verify-release-artifacts.sh) checks bounded
canonical archives before extraction or SBOM scanning. It checks the supplied
SPDX document against the archive's binary, checksums, package relationships
and verification code. It rejects extra JSON documents and build workspace
paths in decoded JSON keys or values, including overwritten duplicate members.

`THIRD_PARTY_NOTICES` inventories the Go standard library and dependencies
selected across all four targets. The generator records legal document paths
and SHA-256 digests, includes each distinct normalized text once, preserves
attribution and rejects forbidden license families and restrictive terms.
Archives include the pinned MPL-2.0 source for `go-version`, `golang-lru` and
the Public Suffix List in `golang.org/x/net/publicsuffix`, with the list's
license. The viewer serves Madoromi's bundled source at `/licenses/madoromi/`.

## Dispatch a release

1. Confirm the current protected `main` commit passed `check`. Verify external
   controls with the release control token supplied to `gh` through `GH_TOKEN`:

   ```sh
   GITHUB_REPOSITORY=CtrlSpice/bargeboard bash scripts/verify-release-controls.sh
   ```

2. Create and push a signed annotated `v0` or `v1` SemVer tag at that commit.
   Omit build metadata. The 131-character ASCII limit keeps archive paths
   representable in canonical USTAR. Dispatch the tag as data to protected `main`:

   ```sh
   tag=v1.2.3
   gh api --method POST repos/CtrlSpice/bargeboard/dispatches \
     --raw-field event_type=release --field "client_payload[tag]=$tag"
   ```

3. A required reviewer approves the `release` environment, which permits only
   `main`. Keep `GORELEASER_KEY` and the repository-scoped `RELEASE_CONTROL_TOKEN`
   in that environment. The latter needs Administration write to read ruleset
   bypass actors, even though verification uses only GET requests.

The final verified read of `main` is the publication decision. Publication
checks the tag title, empty notes and prerelease state and sets `make_latest`
to false. GitHub locks published assets and the tag, but display fields remain
editable. Inspect unpublished drafts before retrying. After a publication
error, the workflow accepts a verified immutable release, removes a confirmed
invalid public release and leaves unknown outcomes for manual reconciliation. Deleting an immutable release prevents reuse of its tag.
