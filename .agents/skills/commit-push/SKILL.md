---
name: commit-push
description: Use when committing and pushing local changes, bumping the version tag, or when a GitHub Actions build failed after a push. Triggers include a dirty working tree, unmerged branches or worktrees to reconcile, files to stage, a new version tag needed, or a build failure to fix.
---

# Commit-Push

## Overview

Commit everything, tag the latest commit with the next patch version, push, and keep pushing fixes until the GitHub Actions build passes. The tag always points at the commit that produced a green build. For milestone releases, optionally review changes since the previous milestone and bring `README.md` / `docs/` in line with the current design before tagging.

## Workflow

### 0. Determine the scope

- **No explicit release instruction from the user** (no mention of releasing, tagging, publishing, or pushing): run in **commit-only mode**:
  - Stage and commit **only the changes produced by the current session** (the files this session created or modified). Identify them from the session's own edit history, and verify against `git status --porcelain` / `git diff`.
  - **Leave changes from other sessions untouched** — do not stage, commit, revert, or tag over them.
  - **Do not tag and do not push.** Skip steps 4–8 entirely.
  - After committing, report to the user: the commit message(s) used, and a summary of the other sessions' changes that were left uncommitted (files and what they appear to be, based on `git status` / `git diff --stat`).
- **Explicit release instruction**: run the full workflow below (steps 1–8).

### 1. Check for unmerged branches/worktrees

- Run `git branch --no-merged main` for unmerged branches, and `git worktree list` for worktrees; check each worktree's branch against the same unmerged list.
- If any exist, **ask the user whether to merge them**. If yes: `git checkout main && git merge <branch>` (resolve conflicts if any), then push main before continuing.
- Never merge without asking. If the user declines, leave them untouched.

### 2. Drain the working tree

- Run `git status --porcelain` to detect staged, unstaged, and untracked files.
- If non-empty: review the diff (`git diff`, `git diff --cached`, and untracked contents), group changes logically, and commit with a descriptive Conventional Commits message.
- Repeat until `git status --porcelain` returns nothing. Never tag or push with a dirty tree.

### 3. Milestone documentation review (milestone releases only)

- Applies only when the user explicitly indicated a **milestone release**. Otherwise skip to step 4.
- **Ask the user whether to run the documentation review.** If declined, skip to step 4.
- Determine the analysis range:
  - Find the previous milestone tag: `git tag -l 'v*.*.0' --sort=-v:refname | head -n 1`.
  - If found, the range is `<prev-milestone>..HEAD`.
  - If none exists, the range is from the first commit to HEAD: `git log --reverse $(git rev-list --max-parents=0 HEAD)..HEAD`.
- Review all changes in that range (`git log`, `git diff <range> --stat`, and the diffs themselves as needed).
- Check whether `README.md` and the design docs under `docs/` still match the current project design (features, architecture, commands, configuration, workflows).
- If anything is outdated or missing, update the docs, then commit the documentation changes (step 2 style: Conventional Commits message describing the doc updates). The tree must be clean again before tagging.
- If the docs already match the current project design (nothing to update), continue directly to step 4: tag and push as usual.

### 4. Push main and wait for CI (before any tag exists)

- `git push` main first. **Never tag a commit whose main CI has not passed** — commits that sit locally un-pushed are never CI-validated, and format/lint drift only surfaces at release time.
- Find the ci run for the pushed commit: `gh run list --workflow=ci --commit <sha> --limit 1` (if not yet created, wait and re-check; push events are occasionally lost — re-push an empty commit to re-trigger).
- Watch it: `gh run watch <run-id> --exit-status` (non-zero exit means failure).
- On failure: pull failed logs (`gh run view <run-id> --log-failed`), fix, commit (step 2 style), push again, and loop — while still **tag-free**. A tag-move loop is unnecessary when the failure is caught here.
- release.yml enforces the same rule as a gate (fails fast if the tag's commit lacks a green main ci run), so this step is not optional.

### 5. Bump the version tag

- Find the latest tag: `git tag -l 'v*' --sort=-v:refname | head -n 1`.
- If none exists, start at `v0.0.0`.
- **Milestone release** (explicitly indicated by the user): bump minor, reset patch: `vX.Y.Z` -> `vX.Y+1.0`.
- Otherwise bump only the patch segment: `vX.Y.Z` -> `vX.Y.Z+1` (never major).
- Tag HEAD (already CI-green from step 4): `git tag vX.Y.Z`.

### 6. Push the tag

- `git push origin vX.Y.Z` (plain `git push` does not push tags; main was already pushed in step 4).

### 7. Wait for the release build job

- Find the run for the pushed tag: `gh run list --commit <sha> --limit 1`.
- Watch **only the run's `build` job** until it completes — do **not** wait for the whole run. `gh run watch` has no job filter, so poll the job instead:
  ```bash
  while [ "$(gh run view <run-id> --json jobs --jq '.jobs[] | select(.name == "build") | .status')" != "completed" ]; do
    sleep 5
  done
  gh run view <run-id> --json jobs --jq '.jobs[] | select(.name == "build") | .conclusion'
  ```
- `build` success -> report and stop. The remaining e2e / release / Docker image jobs keep running in the background; a green build almost always means Docker succeeds, and the multi-arch image build is slow, so there is no need to keep watching it.
- `build` failure -> pull failed logs (`gh run view <run-id> --log-failed`), fix, and go to step 8.

### 8. Fix on failure (loop)

- Pull failed logs: `gh run view <run-id> --log-failed`, diagnose the failure, fix the code.
- Commit the fix (workflow step 2), push main, wait for its ci run to pass (step 4), then **move the tag to the fixed commit**:
  - `git tag -f vX.Y.Z <fixed-sha>` (or HEAD after the fix commit)
  - `git push --force origin vX.Y.Z` (force-move, never delete: deleting and re-pushing the tag turns an existing release into a draft)
- Repeat step 7. Loop until the build job passes.

## Common Mistakes

| Mistake | Fix |
|---------|-----|
| Committing other sessions' changes without a release instruction | Commit-only mode: stage only the current session's files; leave the rest uncommitted (step 0) |
| Tagging/pushing without an explicit release instruction | No release instruction -> no tag, no push (step 0) |
| Merging branches without asking | Ask first; only merge on confirmation (step 1) |
| Missing worktree branches | Check each worktree's branch in `git worktree list` too |
| Tagging while files remain uncommitted | Drain the tree first (step 2) |
| Tagging a commit whose main CI never ran or failed | Two-phase release: push main, watch ci to success, only then tag (step 4) |
| Forgetting untracked files | `git status --porcelain` includes `??` entries — stage them |
| Bumping major/minor | Only patch: `vX.Y.Z` -> `vX.Y.Z+1`; minor only for explicitly marked milestone releases (`vX.Y+1.0`) |
| Milestone release got patch bump | User said milestone -> bump minor and reset patch: `vX.Y+1.0` |
| Skipping the milestone doc review silently | Milestone release -> ask the user whether to review docs (step 3); only skip on their decline |
| Tagging with stale docs after doc updates | Commit doc updates first; tag only when the tree is clean again |
| Tag not pushed | `git push origin vX.Y.Z` explicitly |
| Watching an unrelated run | Filter by the pushed commit sha |
| Waiting for the whole release workflow (e2e / release / Docker image) | Stop once the release run's `build` job succeeds; Docker image usually succeeds and is slow |
| Old tag left on failed commit | Force-move the tag before the next build |
| Generic commit messages | Message must describe the actual diff (Conventional Commits) |
