---
name: do-work
description: Drive a change to agentd end to end — tech-lead plans, go-engineer implements, a PR is opened, code-reviewer and security-reviewer loops run until clean, CI passes, and the PR is merged automatically unless the change needs the owner's approval. Use for any substantive code change (features, refactors, bug fixes touching several files). Skip for typos, one-line tweaks and doc-only edits.
---

# /do-work: plan, build, review, merge

You orchestrate. Do not write the code or the reviews yourself: dispatch the agents, pass findings
between them, do the git and `gh` steps, and decide whether to merge.

The task follows the command. If it is vague, ask one clarifying question before starting.

## Hard rules

- Do not skip or merge steps. Reviews always come from `code-reviewer` and `security-reviewer`, never from you.
- Each review loop has a hard cap of **3 rounds**. Hitting the cap means owner approval is needed.
- Never use `--no-verify`, `git push --force`, `git reset --hard`, or delete branches other than the PR's own.
- Never commit `api-token`, `*.db`, `.env` or other secrets. Stage files by name.
- One short line to the owner per phase: `Step N of 8: <what just happened>. Next: <what>.`

## Merge gate

Merge automatically only when **all** of these hold:
1. Both review loops ended with **no open `blocker` or `should-fix`** findings. Open `nit`s are fine; list them in the PR.
2. CI is green: `gh pr checks <n> --watch` exits 0.
3. GitHub says it can merge: `gh pr view <n> --json mergeable,mergeStateStatus` shows `MERGEABLE` and `CLEAN`.
4. **No approval trigger** fired. A trigger fires when any of these is true:
   - the tech-lead plan, a triage, or either reviewer said `Owner approval needed: yes`;
   - `git diff --name-only origin/main...HEAD` includes `go.mod`, `go.sum`, `migrations/`,
     `internal/gateway/`, `internal/policy/`, `internal/state/system/`, `internal/api/session.go`,
     `cmd/agentd/keychain.go`, `CLAUDE.md`, `.claude/`, `.golangci.yml` or `.github/`;
   - the diff changes the `## Invariants` section of `ARCHITECTURE.md`;
   - the diff removes a command, flag or API route, or deletes stored data;
   - a review loop hit its 3-round cap, or tests could not be made to pass.

If the gate passes, merge without asking. If a trigger fires, **do not merge**: post a PR comment
starting `Needs owner approval:` with each reason on its own line, then stop and tell the owner the
reasons, the PR URL, and that replying `merge` will merge it. When the owner replies `merge`, re-check
conditions 1–3 and merge.

## The workflow

### 1. Check the starting point

Run `git status --porcelain` (ignore `api-token`). If there are other uncommitted changes, stop and
ask the owner whether to commit, stash or leave them; never mix them into this PR. Then
`git switch main && git pull --ff-only`.

### 2. Plan (`tech-lead`)

Dispatch `tech-lead` with the task. Show the owner the plan's summary and file list in a few bullets
and carry on without waiting, unless the plan says `Owner approval needed: yes`. In that case, ask
before implementing: approving the plan does not approve the merge; the merge gate still applies.

### 3. Branch

`git switch -c <change-type>/<branch-slug>` using the plan's values.

### 4. Implement (`go-engineer`)

Dispatch `go-engineer` with the plan. If the plan has independent parts with disjoint files, dispatch
one `go-engineer` per part in a single message so they run in parallel; otherwise run them in order.
If the checks still fail after 2 implementation rounds, stop and ask the owner.

### 5. Open the PR

1. Stage the changed files by name and commit: `<change-type>: <what the user can now do or what no
   longer breaks>`.
2. `git push -u origin <branch>`.
3. `gh pr create` with a body of: Summary (2–4 bullets), Tests, Invariants touched, and the plan's
   owner-approval answer. Keep the PR number.

### 6. Code review loop (`code-reviewer`, cap 3 rounds)

1. Dispatch `code-reviewer` with the PR number. It posts inline comments and returns rated findings.
2. If it returns no `blocker` or `should-fix`, the loop ends.
3. Otherwise dispatch `tech-lead` to triage, then `go-engineer` to apply the fixes it chose.
4. Commit (`bug: address review on #<n>` or similar), push, and reply to each addressed comment with
   the fix commit. For each finding the tech-lead pushed back on, reply with its reason.
5. Go back to 1 for the next round.

### 7. Security review loop (`security-reviewer`, cap 3 rounds)

Same loop with `security-reviewer`, run only after the code review is clean, so the two never give
conflicting fixes for the same lines.

### 8. Merge or hand over

Apply the merge gate.
- **Gate passes:** `gh pr merge <n> --merge --delete-branch`, then `git switch main && git pull --ff-only`.
  Print `Merged: <PR URL>` on its own line.
- **Trigger fired:** follow the steps in the merge gate. Print `Needs approval: <PR URL>` on its own
  line, followed by the reasons.
- **CI failed:** read the failed log (`gh run view --log-failed`), send it to `go-engineer` as a fix
  round, push, and re-check. After 2 failed CI rounds, stop and ask the owner.

## Stopping early

If the owner says stop, pause, or "I'll take it from here", stop at once and report: the step, the
branch, the PR URL if there is one, and open findings. If a step fails in a way you cannot fix (push
refused, a conflict you cannot resolve safely), stop and report it; do not invent a workaround.
