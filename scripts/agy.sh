#!/usr/bin/env bash
# Wrapper around the Antigravity CLI (agy, Gemini models) with the same interface as scripts/codex.sh:
# read-only ask/review, and a repo-limited delegate. A stand-in second opinion while Codex is unavailable.
set -euo pipefail

usage() {
  cat <<'USAGE'
Usage:
  agy.sh ask [-m MODEL] [-e EFFORT] [PROMPT...]
      Ask Gemini a question (read-only: plan mode, sandboxed terminal). Prompt from args, or stdin.
  agy.sh delegate [-m MODEL] [-e EFFORT] [PROMPT...]
      Hand Gemini a scoped coding task; it MAY WRITE files in the repo (accept-edits mode, sandboxed
      terminal). Prompt from args, or stdin. Lists files whose git status changed on stderr.
  agy.sh review [--uncommitted | --base BRANCH | --commit SHA] [-m MODEL] [-e EFFORT] [INSTRUCTIONS...]
      Run a read-only code review. Default target: --uncommitted.
  agy.sh -h | --help

EFFORT: low|medium|high|xhigh|max. MODEL: see `agy models` (default: AGY_MODEL, else the CLI default).
stdout: only the final message. Full transcript: ${TMPDIR:-/tmp}/lightsout-agy/
Env: AGY_BIN overrides the agy binary; AGY_MODEL sets the default model; AGY_TIMEOUT caps a run (default 20m).
Read-only runs fail if the repo's git status changed during the run.
USAGE
}

die() { echo "agy.sh: $*" >&2; exit 1; }

case "${1:-}" in
  -h|--help|"") usage; [ -n "${1:-}" ] && exit 0; exit 2 ;;
esac

if [ -n "${AGY_BIN:-}" ]; then
  agy_bin=$AGY_BIN
elif command -v agy >/dev/null 2>&1; then
  agy_bin=$(command -v agy)
else
  die "agy binary not found (set AGY_BIN, or install the Antigravity CLI)"
fi
[ -x "$agy_bin" ] || die "agy binary not executable: $agy_bin"

# Run from the caller's git worktree when there is one (so a review sees that worktree's changes), else the repo root.
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(git rev-parse --show-toplevel 2>/dev/null || git -C "$script_dir" rev-parse --show-toplevel 2>/dev/null || (cd "$script_dir/.." && pwd))
cd "$root"

sub=$1; shift
case "$sub" in ask|review|delegate) ;; *) usage >&2; die "unknown subcommand: $sub" ;; esac

model="${AGY_MODEL:-}"; effort=""; target=(); rest=()
while [ $# -gt 0 ]; do
  case "$1" in
    -m) [ $# -ge 2 ] || die "-m needs a value"; model=$2; shift 2 ;;
    -e) [ $# -ge 2 ] || die "-e needs a value"; effort=$2; shift 2 ;;
    --uncommitted)
      [ "$sub" = review ] || die "--uncommitted only valid for review"
      target=(--uncommitted); shift ;;
    --base|--commit)
      [ "$sub" = review ] || die "$1 only valid for review"
      [ $# -ge 2 ] || die "$1 needs a value"
      target=("$1" "$2"); shift 2 ;;
    --) shift; rest+=("$@"); break ;;
    *) rest+=("$1"); shift ;;
  esac
done
case "$effort" in ""|low|medium|high|xhigh|max) ;; *) die "effort must be low|medium|high|xhigh|max" ;; esac

if [ ${#rest[@]} -gt 0 ]; then
  prompt="${rest[*]}"
elif [ "$sub" != review ] || [ ! -t 0 ]; then
  prompt=$(cat)
else
  prompt=""
fi

shell_rules="Shell commands run headless with an allowlist: run one plain command per call (git status/diff/show/log/ls-files/grep/rev-parse/blame, go doc/list/vet/version/env), with no pipes, redirections, &&, ;, subshells or cd. Any other command is denied. Use your file-reading and search tools instead of cat, grep, sed or find. Never read files under .git (use git commands instead), and stay inside the repository, the Go module cache and GOROOT."
readonly_rules="You are in a read-only session: inspect files and run read-only commands as needed, but never create, modify or delete any file, and never commit. $shell_rules"
case "$sub" in
  delegate)
    [ -n "$prompt" ] || die "empty prompt"
    preamble="You are implementing a scoped task delegated by another AI engineer in this repository. Follow AGENTS.md. Change only the files the task needs, don't commit, don't touch .golangci.yml, .github/, .claude/ or tools/go.mod, and don't use the network. When done, list the files you changed and anything you couldn't verify. $shell_rules Also allowed: go test/build/mod/generate and make check/test/lint/lint-fix/fmt/fmt-files/fmt-check/tidy-check/build/gen/gen-check."
    prompt="$preamble"$'\n\n'"$prompt" ;;
  ask)
    [ -n "$prompt" ] || die "empty prompt"
    preamble="You are giving a second opinion to another AI engineer working in this repository. $readonly_rules Be direct: state disagreements plainly, cite file:line evidence, and say what you'd verify. Repository conventions are in AGENTS.md."
    prompt="$preamble"$'\n\n'"$prompt" ;;
  review)
    [ ${#target[@]} -gt 0 ] || target=(--uncommitted)
    case "${target[0]}" in
      --uncommitted) desc="the uncommitted changes (staged, unstaged and untracked; use git status, git diff HEAD and read untracked files)" ;;
      --base) desc="the changes on this branch relative to base ${target[1]} (use git diff ${target[1]}...HEAD)" ;;
      --commit) desc="the changes introduced by commit ${target[1]} (use git show ${target[1]})" ;;
    esac
    prompt="You are a senior code reviewer for this repository. $readonly_rules Repository conventions are in AGENTS.md and requirements in PRD.md.

Review $desc. Report only concrete defects (correctness, security, concurrency, error handling, missing tests for acceptance criteria), each with a severity (P0-P3), file:line evidence and a one-line failure scenario. If you find none, say so explicitly. Don't pad with style nits.${prompt:+

Additional instructions: $prompt}" ;;
esac

logdir="${TMPDIR:-/tmp}/lightsout-agy"
logdir=${logdir//\/\//\/}
mkdir -p "$logdir"
stamp=$(date +%Y%m%d-%H%M%S)
log="$logdir/$stamp-$sub-$$.log"
out=$(mktemp "$logdir/.out.XXXXXX")
trap 'rm -f "$out"' EXIT

# Headless runs can't prompt, so every shell command needs an allow-rule (binary + subcommand prefix). Never
# allow command(*) or --dangerously-skip-permissions: read-only runs get git/go inspection, delegate adds builds.
read_cmds=("git status" "git diff" "git show" "git log" "git ls-files" "git grep" "git rev-parse" "git blame"
  "go doc" "go list" "go vet" "go version" "go env")
write_cmds=("go test" "go build" "go mod" "go generate" "make check" "make test" "make lint" "make lint-fix"
  "make fmt" "make fmt-files" "make fmt-check" "make tidy-check" "make build" "make gen" "make gen-check")
allow=("${read_cmds[@]}")
[ "$sub" = delegate ] && allow+=("${write_cmds[@]}")
rules=""
for c in "${allow[@]}"; do rules+="${rules:+,}\"command($c)\""; done
# Reads outside the workspace also need a rule. Allow read-only access to dependency sources (module cache, GOROOT)
# and, from a worktree, the main checkout, so a review of adapter code can read the libraries it wraps.
read_dirs=()
if command -v go >/dev/null 2>&1; then
  for d in "$(go env GOMODCACHE 2>/dev/null)" "$(go env GOROOT 2>/dev/null)"; do [ -n "$d" ] && read_dirs+=("$d"); done
fi
common=$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null || true)
[ -n "$common" ] && [ "$(dirname "$common")" != "$root" ] && read_dirs+=("$(dirname "$common")")
for d in ${read_dirs[@]+"${read_dirs[@]}"}; do rules+=",\"read_file($d)\""; done
settings="{\"permissions\":{\"allow\":[$rules]}}"

args=(--print "$prompt" --output-format text --sandbox --settings "$settings" --print-timeout "${AGY_TIMEOUT:-20m}")
if [ "$sub" = delegate ]; then
  args+=(--mode accept-edits)
else
  args+=(--mode plan)
fi
[ -n "$model" ] && args+=(--model "$model")
[ -n "$effort" ] && args+=(--effort "$effort")

before=$(git status --porcelain 2>/dev/null || true)
rc=0
"$agy_bin" "${args[@]}" </dev/null >"$out" 2>"$log" || rc=$?
# A denied command ends a headless turn with no output. Retry a read-only run once with a pointed reminder.
if [ "$sub" != delegate ] && ! grep -q '[^[:space:]]' "$out" && grep -q 'auto-denied' "$log"; then
  echo "--- retry after a denied command ---" >>"$log"
  args[1]="$prompt

IMPORTANT: a previous attempt ended because it ran a command that isn't allowlisted. Run only single plain allowlisted commands with no shell operators, and read files with your file tools."
  rc=0
  "$agy_bin" "${args[@]}" </dev/null >"$out" 2>>"$log" || rc=$?
fi
after=$(git status --porcelain 2>/dev/null || true)
{ echo "--- final message ---"; cat "$out"; } >>"$log"

if [ "$rc" -ne 0 ] || [ ! -s "$out" ] || ! grep -q '[^[:space:]]' "$out"; then
  echo "agy.sh: agy failed (exit $rc) or returned an empty final message. Log tail:" >&2
  tail -n 40 "$log" >&2
  echo "agy log: $log" >&2
  exit 1
fi

changed=$(diff <(printf '%s\n' "$before") <(printf '%s\n' "$after") | sed -n 's/^[<>] //p' | sort -u || true)
if [ "$sub" = delegate ]; then
  echo "files changed by agy:" >&2
  printf '%s\n' "${changed:-(none detected)}" >&2
elif [ -n "$changed" ]; then
  echo "agy.sh: a read-only run changed the working tree:" >&2
  printf '%s\n' "$changed" >&2
  echo "agy log: $log" >&2
  exit 1
fi
cat "$out"
[ -z "$(tail -c1 "$out")" ] || echo
echo "agy log: $log" >&2
