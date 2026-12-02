# Release tooling

The custom release workflow retains a single GoReleaser publishing job. Full releases build Linux amd64 and macOS arm64 archives; Docker images remain Linux amd64 only. Simple releases default to the amd64 GHCR image plus the managed re-login runtime, uploaded separately because the simple GoReleaser configuration skips archive uploads. The frontend is built once. Release runs are serialized to avoid concurrent updates to moving image tags.

## Version before tag

The `update-version` job uses `release_matrix.py plan` to validate the selected tag and resolve its commit. A tag push fails before building or publishing unless `backend/cmd/server/VERSION` already equals the tag version (without `v`). Commit the VERSION bump first, then tag that commit. Custom suffixes such as `0.2.27-custom.1` are supported. Source builds of that tag then embed the correct version too.

For a manual re-release of a legacy tag whose committed VERSION is stale, explicitly set `allow_version_mismatch=true`. The helper warns and writes the tag version to the run-local VERSION artifact; it never changes the tagged commit or pushes a version commit to the default branch. Frontend and publishing jobs both check out the validated source SHA. The validation tooling is preserved from the workflow revision before checking out the selected application tag, so an old tag need not contain the helper.

## Matrix helper compatibility

The remaining `config`, `collect`, `verify`, `contexts` commands and `release-images.sh` are retained and tested as standalone matrix tooling. They respect this fork's reduced targets, but the custom release workflow does not use the upstream matrix build/publish pipeline. The helper's `--dry-run` mode is not a workflow input: this workflow always publishes, and does not claim to provide a publication-free rehearsal.

## Local checks (Linux)

```bash
python3 -m pip install -r .github/release-tools/requirements-release.txt
python3 -m unittest discover -s .github/release-tools -p 'test_*.py'
bash -n .github/release-tools/release-images.sh
```

Tests mock Docker commands and do not publish images. Do not run the macOS-specific deployment shell tests on Linux.
