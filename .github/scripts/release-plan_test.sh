#!/usr/bin/env bash
# Table test of release-plan.sh: each case builds a throwaway repository with the given tags and checks the outputs.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/release-plan.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

# run_case name "tags (space separated, on the first commit)" head_tag_is_on_head bump dry ref expected_tag expected_resume
# expected_tag "ERR" means the plan must be refused.
run_case() {
  local name=$1 tags=$2 tag_head=$3 bump=$4 dry=$5 ref=$6 want_tag=$7 want_resume=${8:-false}
  local repo="$work/$name"
  mkdir "$repo"
  (
    cd "$repo"
    git init -q -b main
    git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m first
    local t
    for t in $tags; do git tag "$t"; done
    git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m second
    if [[ "$tag_head" == yes ]]; then git tag -f "${tags##* }" > /dev/null; fi
  )
  local sha got_tag got_resume status=0 outfile="$repo.out"
  sha=$(git -C "$repo" rev-parse HEAD)
  : > "$outfile"
  (cd "$repo" && BUMP=$bump DRY_RUN=$dry REF=$ref SHA=$sha GITHUB_OUTPUT="$outfile" GITHUB_STEP_SUMMARY=/dev/null "$script" > "$repo.log" 2>&1) || status=$?
  got_tag=$(sed -n 's/^tag=//p' "$outfile")
  got_resume=$(sed -n 's/^resume=//p' "$outfile")
  if [[ "$want_tag" == ERR ]]; then
    [[ $status -ne 0 ]] || { echo "FAIL $name: expected a refusal, got $got_tag"; failures=$((failures + 1)); return; }
  elif [[ $status -ne 0 || "$got_tag" != "$want_tag" || "$got_resume" != "$want_resume" ]]; then
    echo "FAIL $name: want $want_tag resume=$want_resume, got status=$status tag=$got_tag resume=$got_resume"
    cat "$repo.log"
    failures=$((failures + 1)); return
  fi
  echo "ok   $name"
}

#        name              tags                         tag_on_head bump  dry   ref              want    resume
run_case no-tag            ""                           no  minor true  refs/heads/x     v0.1.0
run_case no-tag-real       ""                           no  patch false refs/heads/main v0.1.0
run_case patch             "v0.1.0 v0.2.0"              no  patch false refs/heads/main v0.2.1
run_case minor             "v0.1.0 v0.2.0"              no  minor false refs/heads/main v0.3.0
run_case major             "v0.1.0 v0.2.0"              no  major false refs/heads/main v1.0.0
run_case prerelease-skip   "v0.2.0 v0.3.0-rc.1"         no  minor true  refs/heads/main v0.3.0
run_case numeric-sort      "v0.9.0 v0.10.0"             no  patch true  refs/heads/main v0.10.1
run_case resume            "v0.1.0 v0.2.0"              yes minor false refs/heads/main v0.2.0 true
run_case major-v2-refused  "v1.4.0"                     no  major true  refs/heads/main ERR
run_case real-off-main     "v0.2.0"                     no  minor false refs/heads/feature ERR
run_case bad-bump          "v0.2.0"                     no  huge  true  refs/heads/main ERR

# Not tested: "the target tag already exists" cannot be reached through the tags (a target above the latest stable tag
# is never a stable tag); the check in the script is a last guard.

[[ $failures -eq 0 ]] || { echo "$failures case(s) failed"; exit 1; }
echo "all cases passed"
