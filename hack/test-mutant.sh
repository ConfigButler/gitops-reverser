#!/usr/bin/env bash
# Breaks one piece of code on purpose, and runs tests to see that they notice. The files in the checkout are not changed:
# the broken one is given to the compiler as an overlay, so a run that is stopped leaves nothing behind.
#
# Usage:   hack/test-mutant.sh <file> <old text> <new text> <package> [test regexp]
# Example: hack/test-mutant.sh internal/git/cluster_versions.go 'before[e.key] = true' 'before[e.key] = false' \
#            ./internal/git TestFolderApply_
#
# Exit code 0: a test noticed. 1: none did, so either a test is missing or the code is not needed. 2: it did not run.
set -euo pipefail

if [ $# -lt 4 ]; then sed -n '2,/^set/{/^set/d;s/^# \{0,1\}//;p}' "$0"; exit 2; fi

dir="$(mktemp -d "${TMPDIR:-/tmp}/test-mutant.XXXXXX")"
trap 'rm -r "${dir}"' EXIT
python3 - "$(realpath "$1")" "$2" "$3" "${dir}" <<'PY' || exit 2
import json, sys
path, old, new, out = sys.argv[1:]
text = open(path).read()
if text.count(old) != 1:
    sys.exit(f"the old text is in {path} {text.count(old)} times; it has to be there once")
open(f"{out}/mutant.go", "w").write(text.replace(old, new))
json.dump({"Replace": {path: f"{out}/mutant.go"}}, open(f"{out}/overlay.json", "w"))
PY

if ! go build -overlay "${dir}/overlay.json" "$4"; then
  echo "the mutant does not compile" >&2
  exit 2
fi
if go test -overlay "${dir}/overlay.json" "$4" -count=1 -run "${5:-.}" >"${dir}/log" 2>&1; then
  echo "SURVIVED: no test noticed"
  exit 1
fi
echo "noticed by:"
grep -E '^ *--- FAIL|^panic:' "${dir}/log" | sort -u
