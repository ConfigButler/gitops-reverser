#!/usr/bin/env bash
# Fail unless the release bundle in DIR (gitops-reverser.tgz and dist/install.yaml) carries VERSION
# everywhere a user reads it: the chart's own version, its appVersion, the image tag it deploys, and
# the image in the plain installer.
#
#   hack/release/verify-bundle.sh VERSION DIR
#
# The bundle is built once, by the CI run of a commit, so its version is that commit's version. A
# release that attaches it to another version installs the previous image, and `helm push`
# overwrites the previous chart without an error. CI runs this on every commit; release.yml runs it
# again before it cuts a release.
set -euo pipefail

if [[ $# -ne 2 || -z "$1" ]]; then
  echo "usage: $0 VERSION DIR" >&2
  exit 2
fi
want=$1
dir=$2
failures=0

check() {
  local what=$1 got=$2 expected=$3
  if [[ "$got" == "$expected" ]]; then
    echo "ok   $what: $got"
  else
    echo "FAIL $what: want $expected, got ${got:-nothing}" >&2
    failures=$((failures + 1))
  fi
}

# The value of every line of stdin that matches PATTERN, unquoted. awk and not yq, because the
# devcontainer and the GitHub runners ship two different programs under that name.
value_of() {
  awk -v pattern="$1" '$0 ~ pattern { gsub(/"/, "", $2); print $2 }'
}

chart=$(tar -xOzf "$dir/gitops-reverser.tgz" gitops-reverser/Chart.yaml)
values=$(tar -xOzf "$dir/gitops-reverser.tgz" gitops-reverser/values.yaml)

check "chart version" "$(value_of '^version:' <<<"$chart")" "$want"
check "chart appVersion" "$(value_of '^appVersion:' <<<"$chart")" "$want"
check "chart image tag" "$(value_of '^  tag: .*x-release-please-version' <<<"$values")" "$want"
check "install.yaml image" "$(value_of '^ +image:' <"$dir/dist/install.yaml")" \
  "ghcr.io/configbutler/gitops-reverser:$want"

if [[ "$failures" -gt 0 ]]; then
  echo "The release bundle in $dir is not version $want." >&2
  exit 1
fi
