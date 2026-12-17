#!/usr/bin/env bash
set -euo pipefail

REPO="${REPO:-skyzea1/cloudrig-slint}"
POLL_SECONDS="${POLL_SECONDS:-180}"
PROGRESS_FILE="${PROGRESS_FILE:-PROGRESS.md}"
# Optional: set AI_FIX_CMD to a headless CLI agent binary (e.g., "gemini" or "claude")
# invoked as: "$AI_FIX_CMD" -p "<prompt>"
AI_FIX_CMD="${AI_FIX_CMD:-}"

log() {
  printf '[%s] %s\n' "$(date -u +'%Y-%m-%dT%H:%M:%SZ')" "$*"
}

update_progress() {
  local status="$1"
  local detail="$2"
  local next_cmd="$3"
  local main_sha
  main_sha="$(git rev-parse --short origin/main 2>/dev/null || echo unknown)"

  cat > "${PROGRESS_FILE}" <<PROGRESS_EOF
# Autonomous Execution Progress

- **Last Updated (UTC):** $(date -u +'%Y-%m-%d %H:%M UTC')
- **Repository:** \`${REPO}\`
- **Base Branch & SHA:** \`main\` @ \`${main_sha}\`
- **Status:** ${status}
- **Details:** ${detail}

## Exact Next Commands to Resume
\`\`\`bash
${next_cmd}
\`\`\`
PROGRESS_EOF
}

wait_for_release() {
  local tag="$1"
  while true; do
    if gh release view "$tag" -R "$REPO" >/dev/null 2>&1; then
      log "Release ${tag} published cleanly."
      return 0
    fi
    log "Waiting for release ${tag} to publish. Sleeping ${POLL_SECONDS}s..."
    sleep "$POLL_SECONDS"
  done
}

watch_pr_and_merge() {
  local pr="$1"
  local expected_tag="${2:-}"
  local attempts=0

  while true; do
    local state
    state="$(gh pr view "$pr" -R "$REPO" --json state --jq '.state')"
    if [ "$state" = "MERGED" ]; then
      log "PR #${pr} is already merged."
      if [ -n "$expected_tag" ]; then
        wait_for_release "$expected_tag"
      fi
      return 0
    fi

    local rollup
    rollup="$(gh pr view "$pr" -R "$REPO" --json statusCheckRollup --jq '
      if (.statusCheckRollup | length) == 0 then "PENDING"
      elif any(.statusCheckRollup[]; .conclusion == "FAILURE" or .conclusion == "TIMED_OUT" or .conclusion == "CANCELLED") then "FAILURE"
      elif all(.statusCheckRollup[]; .status == "COMPLETED" and (.conclusion == "SUCCESS" or .conclusion == "SKIPPED" or .conclusion == "NEUTRAL")) then "SUCCESS"
      else "PENDING"
      end
    ')"

    case "$rollup" in
      SUCCESS)
        log "PR #${pr} CI passed. Regular-merging into main..."
        gh pr merge "$pr" -R "$REPO" --merge --delete-branch
        if [ -n "$expected_tag" ]; then
          wait_for_release "$expected_tag"
        fi
        return 0
        ;;
      FAILURE)
        attempts=$((attempts + 1))
        log "PR #${pr} CI failed (attempt ${attempts}/5). Capturing failure logs..."
        local head_branch
        head_branch="$(gh pr view "$pr" -R "$REPO" --json headRefName --jq '.headRefName')"
        local run_id
        run_id="$(gh run list -R "$REPO" --branch "$head_branch" --event pull_request --limit 5 --json databaseId,conclusion \
          --jq 'map(select(.conclusion=="failure"))[0].databaseId // empty')"
        local err_file="/tmp/pr-${pr}-failure.log"
        if [ -n "$run_id" ]; then
          gh run view "$run_id" -R "$REPO" --log-failed > "$err_file" 2>&1 || true
        fi

        if [ -n "$AI_FIX_CMD" ] && [ "$attempts" -le 5 ]; then
          log "Invoking headless fixer (${AI_FIX_CMD}) for PR #${pr}..."
          "$AI_FIX_CMD" -p "Diagnose and fix CI failure in ${err_file} on PR #${pr} (${head_branch}), verify locally, commit, and push."
          sleep "$POLL_SECONDS"
          continue
        fi

        update_progress "Blocked — CI Failed on PR #${pr}" \
          "Run ${run_id:-unknown} failed after ${attempts} attempt(s); logs saved to ${err_file}" \
          "gh run view ${run_id:-<run_id>} -R ${REPO} --log-failed"
        return 1
        ;;
      PENDING)
        log "PR #${pr} checks still running. Sleeping ${POLL_SECONDS}s..."
        sleep "$POLL_SECONDS"
        ;;
    esac
  done
}

assemble_wave() {
  local wave_branch="$1"
  shift
  local prs=("$@")

  git fetch origin main
  git checkout -B "$wave_branch" origin/main
  git push -u origin "$wave_branch" --force-with-lease

  local pr
  for pr in "${prs[@]}"; do
    log "Processing PR #${pr} -> ${wave_branch}..."
    gh pr edit "$pr" -R "$REPO" --base "$wave_branch" || true
    if gh pr merge "$pr" -R "$REPO" --squash --delete-branch; then
      log "Squash-merged PR #${pr} cleanly."
      git fetch origin "$wave_branch"
      git reset --hard "origin/${wave_branch}"
    else
      log "Conflict on PR #${pr}. Attempting automated rebase..."
      local head_ref
      head_ref="$(gh pr view "$pr" -R "$REPO" --json headRefName --jq '.headRefName')"
      git fetch origin "$head_ref"
      git checkout -B "$head_ref" "origin/${head_ref}"
      if git rebase "origin/${wave_branch}"; then
        git push origin "$head_ref" --force-with-lease
        gh pr merge "$pr" -R "$REPO" --squash --delete-branch
        git fetch origin "$wave_branch"
        git checkout -B "$wave_branch" "origin/${wave_branch}"
      else
        git rebase --abort || true
        update_progress "Blocked — Rebase Conflict on PR #${pr} (${wave_branch})" \
          "Automatic rebase of ${head_ref} onto ${wave_branch} failed." \
          "git checkout ${head_ref} && git rebase origin/${wave_branch}"
        return 1
      fi
    fi
  done
}

usage() {
  cat <<'USAGE_EOF'
Usage:
  scripts/wave-watcher.sh watch <pr-number> [expected-release-tag]
  scripts/wave-watcher.sh assemble <wave-branch> <pr1> [pr2 ...]
USAGE_EOF
}

main() {
  local cmd="${1:-}"
  case "$cmd" in
    watch)
      shift
      if [ "$#" -lt 1 ]; then usage; exit 2; fi
      watch_pr_and_merge "$1" "${2:-}"
      ;;
    assemble)
      shift
      if [ "$#" -lt 2 ]; then usage; exit 2; fi
      assemble_wave "$@"
      ;;
    *)
      usage
      exit 2
      ;;
  esac
}

main "$@"
