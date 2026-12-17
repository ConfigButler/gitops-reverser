#!/usr/bin/env bash
# Searches the random models of the branch worker (internal/git) over many seeds, in parallel, and turns a failure into a
# scenario that stays in Git. A seed is one random run of edits, pushes, applies and late events, checked against an
# independent model of what has to be in Git and in the cluster. `task test` runs a few seeds; this finds the rare orders.
#
# Usage:
#   hack/window-model.sh search <first> <last>   names the seeds that fail, and what each broke
#   hack/window-model.sh replay <seed|file>      prints the steps of one seed or scenario, up to the failure
#   hack/window-model.sh shrink <seed|file> <to> writes the fewest steps that still break the same rule to the file <to>
#
# MODEL is a regular expression for the model, by default FolderApply. The others are TwoGitTargets, KeyedChanges and
# TheWorkerFollows. JOBS is how many seeds run at once, by default the number of processors. With WORKER_LOG=1 a replay
# prints the log of the worker too.
#
# A seed stands for one sequence only while the code that makes steps up stays as it is. So a failure of FolderApply is
# kept as a scenario: shrink it to internal/git/testdata/folder-apply/<what happens>.txt, and `task test` plays it from
# then on. The other models have no scenarios: write a failure of those down as a test of its own.
set -euo pipefail

usage() { sed -n '2,/^set/{/^set/d;s/^# \{0,1\}//;p}' "$0"; exit 2; }

start="$(pwd)"
cd "$(dirname "$0")/.."
dir="$(mktemp -d "${TMPDIR:-/tmp}/window-model.XXXXXX")"
model="${MODEL:-FolderApply}"
run="^TestWindowModel_.*(${model})"
if [ "${model}" = FolderApply ]; then run='^TestFolderApplyModel_Random'; fi

# The repositories of a run are small, and on the disk of a container the runs wait for each other: keep them in memory.
memory=''
if [ -d /dev/shm ] && [ "$(df --output=avail /dev/shm | tail -1)" -gt 50000 ]; then
  memory="$(mktemp -d /dev/shm/window-model.XXXXXX)"
  trap 'rm -rf "${memory}"' EXIT
  export TMPDIR="${memory}"
fi

build() {
  TMPDIR=/tmp go test -c -o "${dir}/git.test" ./internal/git
  cd internal/git # a test runs in the folder of its package
}

# one runs one seed or scenario file, with its log in ${dir}/log.
one() {
  local code=0
  if [[ "$1" =~ ^[0-9]+$ ]]; then
    WINDOW_MODEL_SEED="$1" timeout 300 "${dir}/git.test" -test.v -test.run "${run}" >"${dir}/log" 2>&1 || code=$?
  else
    WINDOW_MODEL_SCENARIO="$(absolute "$1")" timeout 300 "${dir}/git.test" -test.v \
      -test.run '^TestFolderApplyModel_PlaysOneFile$' >"${dir}/log" 2>&1 || code=$?
  fi
  return "${code}"
}

absolute() { case "$1" in /*) echo "$1" ;; *) echo "${start}/$1" ;; esac; }

# steps leaves out what only says that the worker talks to Git.
steps() {
  grep -vE 'Preparing branch|Remote origin|Switching worktree|Reusing existing|revlist|packfile|Reset hard|=== |reached [0-9]+ times' |
    sed -E 's/^ +[a-z_]+_test\.go:[0-9]+: //'
}

search() {
  local first="$1" last="$2" failed
  build
  : >"${dir}/failed"
  : >"${dir}/done"
  # A run of one seed ends with exit code 1 when it fails, and 124 when it hangs. A failure is named at once, and every
  # ten seconds a line says how far the search is.
  seq "${first}" "${last}" | xargs -P "${JOBS:-$(nproc)}" -I{} sh -c '
    WINDOW_MODEL_SEED={} timeout 60 "$0/git.test" -test.v -test.run "$1" >"$0/{}.log" 2>&1 ||
      { echo {} >>"$0/failed"; echo "seed {} failed" >&2; }
    echo >>"$0/done"' "${dir}" "${run}" &
  local searching=$! at=0
  # A search that is stopped leaves no run behind.
  trap 'kill "${searching}" 2>/dev/null; pkill -f "${dir}/git.test" || true; exit 130' INT TERM
  while kill -0 "${searching}" 2>/dev/null; do
    sleep 1
    at=$((at + 1))
    if [ $((at % 10)) -eq 0 ]; then
      echo "$(wc -l <"${dir}/done") of $((last - first + 1)) seeds, $(wc -l <"${dir}/failed") failed" >&2
    fi
  done
  wait "${searching}" || true
  sort -n -o "${dir}/failed" "${dir}/failed"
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
    echo "  seed ${seed}: $(grep -hE 'BROKEN RULE|Messages:|panic:|Error: ' "${dir}/${seed}.log" | tail -2 |
      sed -E 's/^[[:space:]]*(Messages:|Error:)?[[:space:]]+//' | paste -sd ' ' || true)"
  done <"${dir}/failed"
  echo "the logs are in ${dir}"
  exit 1
}

replay() {
  local code=0
  build
  if [ -n "${WORKER_LOG:-}" ]; then export WINDOW_MODEL_LOGS=1; fi
  one "$1" || code=$?
  steps <"${dir}/log"
  rm -r "${dir}"
  return "${code}"
}

shrink() {
  local to
  to="$(absolute "$2")"
  build
  if [[ "$1" =~ ^[0-9]+$ ]]; then
    if one "$1"; then echo "seed $1 does not fail" >&2; exit 1; fi
    steps <"${dir}/log" | sed -n '/# the steps of this seed/,/# the end of the steps/p' | sed -E 's/^ +//' >"${dir}/scenario"
  else
    cp "$(absolute "$1")" "${dir}/scenario"
  fi
  WINDOW_MODEL_SHRINK="${dir}/scenario" "${dir}/git.test" -test.timeout 30m \
    -test.run '^TestFolderApplyModel_MakesAScenarioSmaller$' >"${dir}/log" 2>&1 || { tail -20 "${dir}/log" >&2; exit 1; }
  cp "${dir}/scenario" "${to}"
  rm -r "${dir}"
  cat "${to}"
}

case "${1:-}" in
  search) [ $# -eq 3 ] || usage; search "$2" "$3" ;;
  replay) [ $# -eq 2 ] || usage; replay "$2" ;;
  shrink) [ $# -eq 3 ] || usage; shrink "$2" "$3" ;;
  *) usage ;;
esac
