#!/usr/bin/env bash
# Searches the random models of the branch worker (internal/git/window_model_test.go) over many seeds, in parallel, and
# replays one. A seed is one random run of edits, pushes, applies and late events, checked against an independent model of
# what has to be in Git and in the cluster. `task test` runs a few seeds; this finds the rare orders.
#
# Usage:
#   hack/window-model.sh search <first> <last>   names the seeds that fail, and what each broke
#   hack/window-model.sh replay <seed>           prints the steps of one seed, up to the failure
#
# MODEL is a regular expression for the model, by default FolderApply. The others are TwoGitTargets, KeyedChanges and
# TheWorkerFollows. JOBS is how many seeds run at once, by default the number of processors. With WORKER_LOG=1 a replay
# prints the log of the worker too.
#
# A seed stands for one sequence only while the generator of the model stays as it is: write a failure down as a test of
# its own, named after what happens in it, and not as a seed number.
set -euo pipefail

usage() { sed -n '2,/^set/{/^set/d;s/^# \{0,1\}//;p}' "$0"; exit 2; }

cd "$(dirname "$0")/.."
dir="$(mktemp -d "${TMPDIR:-/tmp}/window-model.XXXXXX")"
run="^TestWindowModel_.*(${MODEL:-FolderApply})"

build() {
  go test -c -o "${dir}/git.test" ./internal/git
  cd internal/git # a test runs in the folder of its package
}

# steps leaves out what only says that the worker talks to Git.
steps() {
  grep -vE 'Preparing branch|Remote origin|Switching worktree|Reusing existing|revlist|packfile|Reset hard|=== |reached [0-9]+ times' |
    sed -E 's/^ +window_model_test\.go:[0-9]+: //'
}

search() {
  local first="$1" last="$2" failed
  build
  # A run of one seed ends with exit code 1 when it fails, and 124 when it hangs.
  seq "${first}" "${last}" | xargs -P "${JOBS:-$(nproc)}" -I{} sh -c \
    'WINDOW_MODEL_SEED={} timeout 120 "$0/git.test" -test.v -test.run "$1" >"$0/{}.log" 2>&1 || echo {}' \
    "${dir}" "${run}" | sort -n >"${dir}/failed"
  if ! grep -q '^=== RUN' "${dir}/${first}.log"; then
    echo "no model matches ${run}" >&2
    exit 2
  fi
  failed="$(wc -l <"${dir}/failed")"
  echo "${failed} of $((last - first + 1)) seeds failed"
  if [ "${failed}" -eq 0 ]; then
    rm -r "${dir}"
    return
  fi
  while read -r seed; do
    echo "  seed ${seed}: $(grep -hE 'Messages:|panic:|Error: ' "${dir}/${seed}.log" | tail -1 | sed -E 's/^[[:space:]]+//' || true)"
  done <"${dir}/failed"
  echo "the logs are in ${dir}"
  exit 1
}

replay() {
  local code=0
  build
  if [ -n "${WORKER_LOG:-}" ]; then export WINDOW_MODEL_LOGS=1; fi
  WINDOW_MODEL_SEED="$1" timeout 300 "${dir}/git.test" -test.v -test.run "${run}" >"${dir}/log" 2>&1 || code=$?
  steps <"${dir}/log"
  rm -r "${dir}"
  return "${code}"
}

case "${1:-}" in
  search) [ $# -eq 3 ] || usage; search "$2" "$3" ;;
  replay) [ $# -eq 2 ] || usage; replay "$2" ;;
  *) usage ;;
esac
