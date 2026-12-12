#!/usr/bin/env bash
# Plans a run of .github/workflows/release.yml: which version is released and whether its tag already exists.
# Inputs come from the environment (never interpolated into code):
#   BUMP     patch | minor | major   how to move up from the latest stable tag
#   DRY_RUN  true | false            a real run is allowed on refs/heads/main only
#   REF      github.ref              refs/heads/main for a real run
#   SHA      github.sha              the commit the run releases
# It reads the tags of the git repository in the current directory and appends tag=, latest= and resume= to
# $GITHUB_OUTPUT. resume=true means: the latest stable tag already points at SHA (an earlier run made the tag and
# failed before the release), so that tag is released again and never recreated or moved.
# Exit 1 with an ::error:: on a refused plan. Tested by release-plan_test.sh (task test-scripts).
set -euo pipefail

out="${GITHUB_OUTPUT:-/dev/null}"
summary="${GITHUB_STEP_SUMMARY:-/dev/null}"
fail() { echo "::error::$*"; exit 1; }

bump="${BUMP:?}"
dry="${DRY_RUN:-true}"
sha="${SHA:?}"
case "$bump" in patch | minor | major) ;; *) fail "unknown bump '$bump' (patch, minor or major)" ;; esac
case "$dry" in true | false) ;; *) fail "dry_run must be true or false, not '$dry'" ;; esac
if [[ "$dry" == false && "${REF:-}" != refs/heads/main ]]; then
  fail "a release is cut from main only: pick main in 'Use workflow from' (a dry run works from any ref)"
fi

# Latest stable tag, highest version first. Pre-release tags (v0.3.0-rc.1) and other tags are ignored.
stable_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
latest=$(git tag --list 'v*' | grep -E "$stable_re" | sort -V | tail -1 || true)

resume=false
if [[ -z "$latest" ]]; then
  tag=v0.1.0 # first release, whatever the bump
  # A pre-release of a higher version (v1.0.0-rc.1) with no stable tag: v0.1.0 would be a release below it.
  pre_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-[0-9A-Za-z.-]+$'
  highest_pre=$(git tag --list 'v*' | grep -E "$pre_re" | sed 's/-.*//' | sort -V | tail -1 || true)
  if [[ -n "$highest_pre" && "$(printf '%s\n%s\n' "$tag" "$highest_pre" | sort -V | tail -1)" != "$tag" ]]; then
    fail "only pre-release tags exist and the highest is for $highest_pre: tag the first stable version by hand, not $tag"
  fi
elif [[ "$(git rev-list -n 1 "refs/tags/$latest")" == "$sha" ]]; then
  # The commit is already tagged: an earlier run failed after pushing the tag. Never move or recreate it.
  tag="$latest"
  resume=true
else
  IFS=. read -r major minor patch <<< "${latest#v}"
  case "$bump" in
    major) tag="v$((major + 1)).0.0" ;;
    minor) tag="v${major}.$((minor + 1)).0" ;;
    patch) tag="v${major}.${minor}.$((patch + 1))" ;;
  esac
fi

# The module path has no /vN suffix: a tag at major >= 2 would not be fetchable as this module.
[[ "$tag" =~ ^v[01]\. ]] || fail "refusing $tag: major >= 2 needs a /vN module path first"
if [[ "$resume" == false ]] && git rev-parse -q --verify "refs/tags/$tag" > /dev/null; then
  fail "refusing to overwrite existing tag $tag"
fi

echo "Next version: $tag (latest stable tag: ${latest:-none}, bump: $bump, resume: $resume)"
{
  echo "### Release plan"
  echo "- latest stable tag: \`${latest:-none}\`"
  echo "- bump: \`$bump\`"
  echo "- version: \`$tag\`"
  echo "- dry run: \`$dry\`"
  if [[ "$resume" == true ]]; then
    echo "- the tag already exists on this commit: it is kept and only the release is created"
  fi
  echo "- fetch it with: \`go get github.com/blackbirdworks/huma-middleware@$tag\`"
} >> "$summary"
{
  echo "tag=$tag"
  echo "latest=$latest"
  echo "resume=$resume"
} >> "$out"
