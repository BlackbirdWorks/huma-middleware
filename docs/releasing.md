# Releasing

A release of this library is a git tag plus a GitHub Release with generated notes. There are no binaries and no images.
It is made by the `Release` workflow (`.github/workflows/release.yml`), never by hand.

## Cut a release

1. Make sure `main` is green.
2. Try it first. A dry run is the default: it computes the next version, runs the build, test, lint and
   vulnerability gates of CI on the head of `main` and creates nothing.

   ```shell
   gh workflow run release.yml --ref main -f bump=minor
   ```

3. Release for real:

   ```shell
   gh workflow run release.yml --ref main -f bump=minor -f dry_run=false
   ```

The run does three things in order:

- `plan` reads the latest stable `vMAJOR.MINOR.PATCH` tag, computes the next version (pre-release tags such as
  `v0.3.0-rc.1` are ignored) and prints it in the job summary. With no tag the first release is `v0.1.0`. It stops, before anything
  is verified or written, when the tag already exists in the repository, when the commit is already released, or when only
  a pre-release tag of a higher version exists.
- `verify` runs the task targets of `ci.yml` (build, tests with the 100% coverage floor, allocations, lint, tidy,
  govulncheck) on the commit to be tagged. When a gate fails, nothing is tagged.
- `release` (skipped on a dry run) creates the annotated tag on that commit and the GitHub Release with generated notes,
  marked latest. It uses only the repository `GITHUB_TOKEN` and never moves an existing tag. A real run is refused on
  any ref but `main`; only one publishing run goes at a time.

The summary ends with the line to fetch the release: `go get github.com/blackbirdworks/huma-middleware@<tag>`. The Go
module proxy may need a few minutes before it serves a new tag.

## Versions while the library is v0

| `bump` | Use it for | From `v0.2.0` |
|---|---|---|
| `patch` | fixes only, no API change | `v0.2.1` |
| `minor` | a breaking change, a new minimum Go version, new features | `v0.3.0` |
| `major` | the stable `v1.0.0`; choose it once, on purpose | `v1.0.0` |

`v2` and above are refused: they need a `/v2` module path first.

## When a run fails half way

- A gate failed in `verify`: nothing was created. Fix `main` and run again.
- The tag was created but the release was not: run the workflow again with the same inputs while `main` is still on
  that commit. The plan finds that the latest stable tag already points at the commit, keeps the tag and only creates
  the release.
- If `main` moved on in between, create the release by hand for the existing tag:

  ```shell
  gh release create <tag> --verify-tag --generate-notes
  ```

- A tag with a release is final. A wrong release is fixed by a new patch release, not by moving or deleting the tag.

The version computation is `.github/scripts/release-plan.sh`; `task test-scripts` (run by CI) tests it.
