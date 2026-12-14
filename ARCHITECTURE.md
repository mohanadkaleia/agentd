# agentd architecture

agentd is a personal agent that runs continuously on one Mac mini: one Go
process, one SQLite database, any model provider. This document is the domain model and the rules
the code enforces. The README covers installing it; [docs/guide.md](docs/guide.md) covers each feature.

## Principles

1. **Autonomy is the default; the boundaries are code.** The model decides *how* to do the work.
   Deterministic code decides *what it may do*: every side effect goes through the policy gateway.
2. **Everything that matters is durable.** Assignments, tasks, conversation checkpoints, actions,
   events and notifications live in SQLite. A restart or `kill -9` loses no work and repeats no
   side effect.
3. **The engine is domain-agnostic.** Portfolio monitoring, refund disputes and apartment searches
   are configurations of the same parts. No domain logic lives in the runner.
4. **Spend the model only where judgement is needed.** Deduplication, routing, grouping, scheduling
   and limits are deterministic code that runs before any model call.

## Domain model

```mermaid
classDiagram
    direction LR
    class Assignment {
      kind: project | responsibility
      objective
      status
      policy (tools, limits)
      state (agent-maintained JSON)
    }
    class Project {
      completion criteria
      ends: completed | cancelled
    }
    class Responsibility {
      notification policy
      budget per period (required)
      ends: revoked
    }
    Assignment <|-- Project
    Assignment <|-- Responsibility
    Assignment "1" --> "*" Route : listens via
    Assignment "1" --> "*" Schedule : wakes via
    Assignment "1" --> "*" Task : owns
    Assignment "1" --> "*" Notification : emits
    Route --> Task : creates or joins
    Schedule --> Task : creates
    Event "*" --> "*" Task : linked
    Task --> Task : delegates / follows up
    Task "1" --> "*" Run
    Run "1" --> "*" Action
    Action "0..1" --> "1" Approval
    Task ..> Skill : loads
```

| Concept | What it is | Owns | Does not own |
|---|---|---|---|
| **Assignment** | Something agentd is responsible for. Either a Project or a Responsibility. | Objective, policy (tool rules + limits), status, durable state, budget. | How the work is done. |
| **Project** | A finite, goal-driven assignment with explicit completion criteria. | Completion criteria. Ends `completed` or `cancelled`. | Notifications policy, periodic budget. |
| **Responsibility** | A persistent, potentially indefinite assignment agentd manages until paused or revoked. | Notification policy, a budget that resets every period. Ends only when `revoked`. | A completion state. It is never "done". |
| **Route** | A deterministic rule: events of this source/kind whose payload matches → a task. Optionally groups events by a payload field. | Matching, grouping, which skills the task loads. | Any judgement; it never calls a model. |
| **Schedule** | A recurring wake-up for an assignment. | Interval, next fire time, skills. | Catch-up: missed slots during downtime fire once. |
| **Event** | Something that happened outside, stored once per `(source, external_id)`. | Payload (untrusted data). | Instructions. |
| **Task** | One durable unit of work for an assignment. Created by a person, route, schedule, follow-up or delegation. | Objective, lifecycle, tool allowlist, skills, limits. | Scheduling itself or permission to act. |
| **Run** | One checkpointed conversation that executes a task. Resumed, not restarted, after a crash. | Messages, step count. | Side effects. |
| **Action** | One proposed tool call, persisted before it runs, keyed `run:step:call`. | Status, result, provider id. | Its own authorization. |
| **Skill** | Reusable know-how a task can load: instructions (and the tools it expects). | Nothing at runtime. | Scheduling, autonomy, permissions. A skill never grants a tool. |
| **Notification** | A message for the user in a durable outbox, deduplicated per assignment. | Severity, dedup key, delivery status and attempts. | Delivery channel (an adapter such as ntfy). |
| **Approval** | A human decision bound to one action's exact arguments, with an expiry. | Decision. | Anything beyond that one action. |

### Lifecycles

```mermaid
stateDiagram-v2
    direction LR
    state "Project" as P {
        [*] --> active
        active --> paused
        paused --> active
        active --> completed
        active --> cancelled
        paused --> cancelled
    }
    state "Responsibility" as R {
        [*] --> r_active
        r_active --> r_paused: user or budget
        r_paused --> r_active: user, or budget window rolls over
        r_active --> revoked
        r_paused --> revoked
        r_active: active
        r_paused: paused
    }
```

The database enforces this per kind (a responsibility cannot be `completed`; a project cannot be
`revoked`), and `paused_by` records whether a person or the budget paused it. Budget pauses lift
themselves when spend falls back under the cap for the current window; a person's pause never does.

Task lifecycle (unchanged): `ready → running → {completed | waiting_approval | waiting_event |
retryable | blocked}`, with leases so a crashed worker's task is picked up again.

## How a responsibility runs

```mermaid
flowchart LR
    SRC["Event sources<br/>(adapters)"] --> INBOX[("Event inbox<br/>dedup by source + id")]
    INBOX --> ROUTER{"Routes<br/>match + group"}
    ROUTER -- "open task for same key" --> LINK["Link event<br/>to open task"]
    ROUTER -- "no open task" --> TASKS[("Tasks")]
    SCHED["Schedules"] --> TASKS
    FOLLOW["schedule_followup"] --> TASKS
    TASKS --> RT["Runner<br/>lease, checkpoint,<br/>skills + state in prompt"]
    RT --> BUDGET{"Budget for<br/>this period?"}
    BUDGET -- "exhausted" --> PAUSE["Pause assignment<br/>(auto-resumes)"]
    BUDGET -- "ok" --> MODEL["Model"]
    MODEL --> GW{"Policy gateway"}
    GW --> TOOLS["Tools"]
    GW --> OUTBOX[("Notification outbox<br/>dedup + severity + daily cap")]
    GW --> STATE[("Assignment state")]
```

1. An event arrives and is stored once.
2. A route matches it deterministically. If the route groups by a field (e.g. `symbol`) and an open
   task already exists for that value, the event is linked to that task instead of creating new
   work.
3. Schedules and agent-planned follow-ups create tasks at their due time, exactly once.
4. The runner leases a task, loads the assignment's state and the task's skills into the system
   prompt, and checks the budget for the current period before every model call.
5. Every tool call, including `notify` and `update_state`, goes through the gateway: assignment
   active, task allowlist, policy rule, rate limit, approval if required, then dispatch.
6. The agent keeps the responsibility's state current (`update_state`) and books its own next
   wake-up (`schedule_followup`) when something needs checking later.

## The eight requirements

| # | Requirement | Where it lives |
|---|---|---|
| 1 | Objectives, triggers, schedules, permissions, notification policies, budgets | `assignments` (objective, policy, notification policy, budget period), `event_routes`, `schedules`. A responsibility cannot be created without a periodic budget and a notification policy. |
| 2 | Durable tasks in response to events | Event inbox → routes → tasks, in one transaction, keyed so each event creates at most one task per route. |
| 3 | Tasks invoke skills; skills own no scheduling or autonomy | `skills` package: instructions loaded into a task's prompt. A skill has no trigger, schedule, budget or permission fields, and never widens the task's tool allowlist. |
| 4 | Persist across restarts | Everything is in SQLite; covered by restart tests at every layer. |
| 5 | Plan follow-up work and future wake-ups | `schedule_followup` (one-off) and schedules (recurring); both idempotent across crashes. |
| 6 | No duplicate alerts, repeated work or unnecessary LLM calls | See the next section. |
| 7 | Current state, recent activity, next expected action | `overview` package and `agentd show <id>`: state, spend vs budget, open tasks, last 10 audit entries, and the next expected action derived from approvals, running/ready tasks and schedules. |
| 8 | All actions subject to the policy gateway | Unchanged. `notify` and `update_state` are ordinary tools, so policy, allowlists, rate limits and approvals apply to them too. |

## Avoiding duplicates and wasted model calls

Each layer removes work before the next, more expensive one:

| Layer | Mechanism | Prevents |
|---|---|---|
| Inbox | Unique `(source, external_id)` | The same event processed twice. |
| Routes | Deterministic payload match | Model calls on irrelevant events. |
| Grouping | `coalesce_field` + one open task per key | Ten updates about one thing becoming ten investigations. Events grouped before a run starts are in its opening messages; events grouped mid-run must be read (`task_events`) before the task may finish. |
| Tasks | `origin_key` on every system-created task | Duplicate tasks from retries, restarts or repeated schedule fires. |
| Runner | Checkpointed runs; restarts resume, never replay. A call id repeated within one model reply is renamed before the reply is stored, so each call gets its own action. Once a run's request passes 200 KB, its older steps are shown to the model as one stored summary (a `summary` row of the run with the index its full steps resume from), with the opening, the owner's notes word for word, a count by code of the tool calls no longer shown and the newest steps in full; the stored transcript is never trimmed, and a restart reuses the stored summary | Re-asking the model for steps already taken; a call never running, or taking another call's result, because a model reused an id; a long task failing because its transcript no longer fits the model, or paying for the whole transcript on every step; a second summary after a restart. |
| Gateway | Action ledger + reconcile before retry | Repeating a side effect whose outcome is unknown. |
| Outbox | Dedup key within a window, severity floor, daily cap | Alerting the user twice about the same issue, or too often. |
| Budget | Worst-case cost reserved atomically before each call, settled with the real cost after | Runaway spend, including several workers each passing the check at once; the responsibility pauses and resumes itself next period. |

## Invariants

1. Every tool call is persisted as an action, keyed `run:step:call`, before it runs.
2. Policy is evaluated by code on every dispatch; no rule means deny.
3. An approval binds to the action's exact argument hash and expires.
4. A crash mid-dispatch is reconciled with the provider before anything is retried. A tool answers
   happened, did not happen, or unknown; only a tool with authoritative evidence may say "did not
   happen". Unknown blocks the task, and housekeeping rechecks it every minute until the provider
   confirms it or a person resolves it.
5. A task completes only when its success criteria have recorded evidence.
6. Each event, schedule slot, follow-up and delegation creates at most one task, even across crashes.
7. A task's tool allowlist is enforced by the gateway; a worker never gets a tool its parent lacks, and a skill never grants one.
8. Every model call's cost is recorded with the step it produced; reaching the cap pauses the assignment and resuming continues the same run.
9. A rate-limited tool reserves its slot in the same transaction that marks the action dispatching.
10. A responsibility always has a periodic budget and a notification policy, and can never complete; only a person can revoke it.
11. Only adapters import provider SDKs, and only `cmd/` picks an adapter (`internal/archtest`).
12. Emergency stop is a durable flag checked at every point of execution: no task is claimed, no model call starts, and no tool dispatches while it is set. Intake (events, schedules) keeps recording work for later. A model call already in flight finishes, but its tool calls do not run.
13. No event linked to a task is silently dropped: it is either in the run's opening messages or the task cannot finish until it has read it (when its policy allows `task_events`).
14. A task's lease is renewed by a heartbeat for as long as it executes, and every dispatch and model-step write is fenced on that lease in the same transaction; a reclaimed task always resumes its latest run. A lease counts only while unexpired: an expired lease cannot be renewed, fence a write or start a dispatch, even if nobody has reclaimed it yet. Any renewal error stops the work, so a heartbeat failure is never mistaken for a renewal. Release still accepts an expired but unclaimed lease, because it only records an outcome that already happened.
15. Agent-written state is shown to the model as labelled data, never as part of the system prompt.
16. The HTTP API refuses every request without the bearer token, including when no token is configured, and agentd refuses to bind it to every interface.
17. A project completes on its own only when every completion criterion has recorded evidence and none of its actions has an unknown outcome. Evidence is either an ingested event that matches the criterion (source, kind and payload fields, received after the project was created) or an owner's `agentd confirm`. The model has no tool that records evidence, so a task finishing or an email being sent never completes a project. Evidence is append-only and recorded once per criterion.
18. An obligation is judged only by recorded evidence (a delivered notification, a successful action, or a received event), never by a schedule having fired. An overdue obligation gets at most one remediation task per missed interval, none while an earlier one is still open or blocked, and an escalation to the owner after three missed intervals; an obligation about an outside feed notifies instead of spawning work. Nothing happens for a paused, revoked or halted assignment.
19. A run talks to one model. It is pinned when the run opens, to the first configured model the assignment's `models` policy allows, and changes only before the model's first reply (fallback after an error) or when the pinned model is gone and the conversation holds no provider-private data. Every switch is audited, a local-only assignment is never sent to a cloud model, and a chat task whose run was on a local model while any assignment is local-only, later turns and summaries of its conversation, and the helper and follow-up tasks it starts, run only on local models.
20. A tool that is not registered when its persisted call comes up never crashes the process. A prepared or approved call waits for it with backoff, making no model call and counting no failure, and is authorized against the live tool once it returns; after 24 hours the task blocks and the owner is notified once. An interrupted dispatch whose tool is gone has an unknown outcome (invariant 4). A panic in one task fails only that attempt, and a panic in housekeeping is logged; the other workers keep running.
21. An MCP tool runs only under a definition the owner accepted. Installing or connecting a server grants nothing, and a definition that changed since acceptance cannot dispatch until accepted again.
22. An MCP tool is a write unless the owner declared it a read; server annotations are never applied. An interrupted MCP write is retried only when the owner declared it idempotent, and is settled without a person only by finding its marker through a declared lookup.
23. An MCP server never gets model access, the owner's attention or files through the protocol: agentd offers no sampling, elicitation or roots, sends no server instructions to a model, and starts a local server with only `PATH`, `HOME` and its configured environment.
24. One owner message makes at most one conversation turn, across retries, reconnects and crashes: the message and its turn are written in one transaction, and a repeated client message id returns the stored message. A conversation runs one turn at a time; messages that arrive meanwhile wait for the next turn, which sees all of them in order. A turn waiting for the owner's decision on a card does not hold up the next one. A turn's reply is written in the transaction that completes its task, and a turn that fails or is cancelled leaves a message saying so. A turn never reaches a model without the owner messages it answers: its model view keeps every message from its first owner message on.
25. Only the owner decides an approval, through code: a button, the CLI, the API, a slash command, or a direct reply to an approval card that is exactly `approve`, `yes`, `reject` or `no`. No tool approves, and only the owner's own messages are parsed for commands, never text from a model, a tool or an email. A decision from a card is refused unless the approval is still pending and its argument hash still matches the card.
26. Chat grants nothing by itself. The chat can draft a new assignment, a policy, a schedule, a route, a task, a resume or the owner profile, but each draft is an action whose decision is fixed in code to the owner's approval: a policy that allows a propose tool is refused when it is set, and ignored at dispatch. A draft takes effect only through the same code `agentd create`, `agentd policy` and `agentd profile set` use, in one transaction that records which action applied it, so a crash is reconciled without guessing. Lifting the emergency stop, revoking, cancelling, completing, confirming a criterion, resolving an outcome and accepting an MCP tool have no tool at all. Only pausing, which narrows what runs, takes effect without approval.
27. Text reaches a task as an instruction only as the owner's own words, copied by code: a note (`agentd tell`, `/tell`, the API, or the chat's `forward_owner_message`, which chooses only the target) or an answer to the task's own question. A note is appended to the run at a step boundary, after pending tool results, in a transaction fenced on the lease, exactly once; a task cannot complete while a note is unread. A note changes no tool, permission or budget.
29. A model choice narrows within policy and never widens it. A run's model comes from the owner's choice for the task, then for the conversation, then the assignment's preference, then the task's tier, then the default, and every candidate passes the assignment's `models` limits, and the conversation's local hold (invariant 19) beside them, first; only the owner (by command, CLI, API or web), the assignment file, or a draft the owner approved (invariant 26: a new job, a policy, a schedule or a route, whose card names the model it would run on) can make a choice, escalation after a failed run moves one tier up within the same limits, and no tool writes a choice without that approval. The choice is recorded with the run, and a change applies at a step boundary only when the transcript holds no provider-private data. A fork's model is the one exception to who chooses: code sets it to the model of the run the fork copies, still inside the chat's `models` limits, and a fork that cannot get that model is refused.

## Example: Portfolio Intelligence is configuration

[`docs/examples/portfolio-intelligence.json`](docs/examples/portfolio-intelligence.json) defines the
whole responsibility: objective, tool rules, a $20 per 30-day budget, notification policy, two routes
(price moves and news, grouped by `symbol`) and a daily brief. Its skills are plain Markdown in
[`docs/examples/skills/`](docs/examples/skills/).

```bash
agentd -skills docs/examples/skills create docs/examples/portfolio-intelligence.json
agentd show <rsp_id>
```

To make it live, only edge pieces are needed, none of them in the runner:

- an **event source** that emits `market/price.moved` and `news/article.published` events;
- live holdings from a broker (a snapshot file works today: `-holdings`);
- (phone delivery already exists: `agentd ntfy setup`).

## Integrations

Integrations live in `internal/tools/<name>` and plug in at the edges only: they contribute
tools (which go through the gateway like any other) and event sources (which feed the inbox). The
runner never imports them; `cmd/` wires them in.

**Gmail** (`internal/tools/gmail`): a small REST client, OAuth with PKCE and a loopback
redirect, credentials in the keychain; a token refresh never follows a redirect and gives up after 1
minute per attempt (up to 2 minutes, since oauth2 may retry with the other auth style); calls queued
behind a stuck refresh each try again in turn, so one of them can wait longer. Every outgoing message carries a `Message-ID` derived from
the action's idempotency key; after a crash or an ambiguous error the tool searches Sent/Drafts for
that id before anything is retried. A search miss is never treated as "not sent": Gmail's index
can lag, so a miss leaves the action unresolved and the task blocked until a later recheck finds the
message or a person resolves it with `agentd resolve`. Reads are scoped by the policy rather than by the query: the `resources` of a
`gmail_search` or `gmail_read` rule list correspondents (`a@b.com` or `@b.com`), and the tool drops
every message whose From, To and Cc all fall outside them before anything reaches the model, so a
guessed message id or a broad search returns nothing out of scope. `gmail_send` takes exactly one recipient so
policy can allow-list contacts; anything wider must be a draft. The inbox watcher follows Gmail's
history from the moment it is connected (no backfill) and recovers from an expired history id by
re-scanning the last two days, deduplicated by message id.

**MCP servers** (`internal/tools/mcp`): the official Go SDK, over stdio for local servers
and Streamable HTTP for hosted ones; the only package allowed to import it. Remote servers use
HTTPS only (plain HTTP for loopback), never follow a redirect to another host, and never retry a
`tools/call` inside the transport. A request whose body was never read (connection refused) or that
the server answered 401/403 is "not executed"; a timeout, reset or 5xx after sending is ambiguous.
OAuth sign-in (`agentd mcp auth`, PKCE, protected-resource and authorization-server discovery,
dynamic registration or a preregistered client) runs in the foreground; the token is bound to the
server URL, kept in the keychain or the secrets directory, and refreshed one at a time. A server
that rejects agentd's credentials enters a needs-sign-in state: its tools are not offered, calls
wait, and one notification goes out; a new sign-in is picked up without a restart. Secrets in the
config are references, never literals, and never reach the database, logs, prompts or argv. Each
server has one state (connecting, ready, needs_review, needs_auth, failed, disabled), mirrored to
`mcp_servers` so the CLI and API can show it; state changes are audited. A supervisor reconnects
dropped servers with backoff (1 s doubling to 5 min) and gives up after five failures in an hour
until `agentd mcp restart`, which reaches the running process through the database. The tool
registry never changes after startup: every tool known from the pinned table is registered even if
its server is down, and a tool whose server is not connected reports itself unavailable, so its
calls wait. Calls per server are capped, and a local server whose call exceeds its time limit is
restarted. A write's recovery is opt-in and owner-declared: `idempotent` lets an unclear outcome
count as "did not happen" (audited as `action.assumed_idempotent`), and `reconcile` injects a marker
derived from the idempotency key at dispatch, without changing the persisted arguments or their
approval hash, then looks it up through a declared, accepted read tool. A hit is "happened", a miss
stays unknown unless the owner declared the lookup authoritative after an age, and a lookup error is
unknown. Recheck settles both ways and makes no lookups while halted. Polls (`poll` in the config)
turn new items from an accepted read tool into inbox events through `Scheduler.Ingest`, without a
model call: the first poll records what exists, later polls emit unseen ids (namespaced by server
and poll, so `(source, external_id)` deduplicates overlaps and restarts), at most `max_events` per
poll, with only mapped fields in the payload. They pause while halted, while the server is down or
needs sign-in, or while the tool is not accepted, back off on errors, and after three failures in a
row notify the assignments routing that source that the feed is failing. Each remote tool becomes one `tools.Tool` named `<server>__<tool>`, so the
runner and gateway see nothing new. The client offers servers no sampling, elicitation or roots, so
a server cannot spend the model budget, prompt the owner, or ask for files. A child process gets
only `PATH`, `HOME` and its configured env. Server annotations (`readOnlyHint` and the rest) are
self-reported and never trusted: a tool is a write unless the owner declares it a read in the
config, and a declared read the server itself marks destructive is refused. A write that provably
never left (not connected, method not found, invalid params) is "not executed"; anything else that
fails, including a result the server flags as an error, has an unknown outcome and blocks the task,
because the protocol has no idempotency keys. A read that fails is just failed, and an interrupted
read runs again. The owner may also name the argument (`channel_id`, `message.channel`) whose value
is the policy resource; a call missing it, or naming several values, is an argument error before
anything is sent. Policy rules name exact tools; there are no wildcards, because a server update
could add a tool a pattern would silently allow. Each tool's definition (name, description, schema,
annotations, as the server sent them) is hashed and recorded in `mcp_tools`; only a definition the
owner accepted (`agentd mcp accept`, or the API with the exact hash they saw) is offered or run,
and the definition a model sees (a run's tool list, the chat's `list_tools`) is taken from the
listing that check read, so a relisting cannot slip an unchecked one in; a pinned tool that cannot
offer its definition this way is never shown. A
changed or removed tool is unavailable (its calls wait, per invariant 20) until reviewed, and an
action records the definition hash it was proposed under, so it never dispatches under another.
Descriptions are cleaned of control and format characters (bidi, tag, zero-width and soft-hyphen
characters among them), line and paragraph separators, variation selectors (so an emoji's U+FE0F
too) and other default-ignorable characters such as Hangul fillers, and capped before they reach a
prompt; the review screen shows each of them as an escape, and the hash covers the original text.
A tool whose input schema holds such a character in a property name or a string value other than a
description or title cannot be accepted, and one accepted before is unavailable; `agentd mcp
review` says where. Server `instructions` are kept for the owner's review
and never sent to a model.

**Notification delivery** (`notify.Deliverer`, `internal/notify/ntfy`): housekeeping claims
each pending notification by pushing its next attempt two minutes out, sends it through the
configured channel, and records the result. Transient failures retry with doubling backoff (30 s up
to 1 h); a permanent failure, or the eighth attempt, parks it as failed with the error, which
`agentd notifications` and the API show. Delivery is at least once: a crash between the push and
the record re-sends it after the claim lapses. Nothing is delivered while halted, and pending
notifications of a revoked or cancelled assignment are suppressed. Suppression, dedup and the daily
cap are decided when the notification is created and never revisited. By default the push says only
which assignment needs attention; `-full` includes the title and text. The ntfy topic is a secret
kept in the keychain.

## Control surface

The HTTP API (`internal/api`) exposes assignments, tasks with transcripts, the approvals inbox, the
notification outbox, event intake, the audit log as a live SSE stream, usage, and the emergency stop.
The command center (`internal/api/ui`, served at `/`) opens on the conversation (`/api/conversations/...`,
with a per-conversation SSE stream that wakes on in-process changes and resumes by message sequence)
and renders every model, tool and project text as text nodes through a small allow-list Markdown
reader that never produces HTML, images or links. It is a client of this same API through a browser session (HttpOnly cookie plus a CSRF header), started from the API token or from a single-use, one-minute login code that only a bearer-token caller (`agentd open`) can mint; it is the only way a phone or dashboard reaches agentd; it holds no state of its own and goes through
the same stores and gateway as the runner. Provider-native model payloads never leave the process.

## Conversation

How a turn runs:

1. The owner's message is stored, and in the same transaction a turn task is created for it (or it
   joins a turn that has not started yet). A slash command or a reply to a card is handled by code
   instead and never makes a turn.
2. The interactive worker claims the turn at once (or within 200 ms when the message came from
   another process).
3. Its opening messages are built by code: the chat prompt, the situation block, the summary,
   the ids of the owner's messages, and the recent window.
4. The model answers, possibly calling read tools, drafting a proposal (which waits for the owner's
   approval without holding up the conversation), passing an owner message on, or pausing work.
   Each call goes through the gateway like any other tool call.
5. The final reply is written to the conversation in the transaction that completes the task; a
   failure or a cancel leaves a plain message instead. The next queued turn, if any, starts.

`internal/chat` is the owner's conversation with agentd. Each owner message becomes a **turn**: an
ordinary task of the built-in **chat** responsibility, so a turn is leased, checkpointed,
budgeted, fenced and audited like any other work, and the runner knows nothing about chat beyond
an `Opener` hook that supplies a turn's opening messages and a release hook that records its reply
(`internal/archtest` keeps the engine from importing `internal/chat`).

- **What the model sees** is built by code each turn: the chat prompt (identity, rules, and a
  hand-written reference to what agentd can do and the exact command that sets up each
  connection), a situation block (the emergency stop, what waits on the owner and recent drafts; then
  an "About this agentd" part naming the turn's model and whether it is local, whether Gmail and
  phone notifications are connected, each MCP server with its state and how many of its tools there
  are and how many are not available now, which its state explains (`list_tools` names them, so
  many MCP tools cannot crowd out the assignments), the other tools jobs can be given and the tools this conversation may call;
  then live assignments with their next expected step), the owner profile when there is one,
  the rolling summary of older conversation, and the most recent 30 messages capped at 32 KB. Only
  the owner's own messages are presented as the owner speaking; the rest is labelled data. The
  **owner profile** (at most 4 KB, in `system_state`; refused if it holds an invisible or control
  character other than a line break, a tab or a zero-width joiner or non-joiner, so a card cannot
  hide text a model would read) holds the owner's preferences: what to call
  them, their time zone, how they like to be told things. The owner writes it with `agentd profile
  set` or approves a `propose_profile` draft; since its text may come from a model's draft, it is
  sent as a labelled message that grants nothing, never as system prompt. It goes to whichever
  model the turn uses, cloud included. When
  enough messages scroll out of that window, a small summary task folds them into the summary. The
  stored conversation is never trimmed.
- **The chat** is created at startup (`chat`, 5 USD per 30 days). It cannot be
  completed or revoked; pausing it stops replies but keeps messages. Its default policy offers no
  tools that reach outside agentd. The owner may add tools with `agentd policy` like any assignment,
  but the chat reads project content that may carry injected text, so a mail, web or MCP tool
  there is a path from that text to the outside world.
- **Read tools** let the chat answer "what is going on?": `list_assignments`,
  `get_assignment`, `get_task`, `list_waiting_on_owner`, `recent_activity`, `get_usage` and
  `list_tools`. They see every assignment, so they are `tools.Restricted` to the chat: the
  runner never offers them elsewhere and the gateway denies them elsewhere whatever a policy says.
  `get_task` returns a digest (tools called and their status, the step notes, the last agent message)
  and shows one action's raw result only when asked, wrapped as untrusted data. Step notes are what
  the worker wrote next to each step's tool calls, so the chat can say why a step happened without
  reading a transcript: model-written, labelled as data, one line of at most 300 characters each,
  oldest first, paged with `notes_offset`, and withheld with the rest of a local-only assignment.
  When neither the saved state nor the notes answer ("what did the airline's email say?"),
  `get_task` with `search` scans the transcript of the task's latest run for a word or short
  phrase (3 to 200 bytes, matched literally, any case) and returns the text around each match with
  its step, time and source (the task's input, an agent message, or a tool result and its tool):
  at most 5 passages a call, 600 bytes each, oldest first, paged with `search_offset`, labelled as
  untrusted data and withheld for a local-only assignment like the rest. Each message is redacted
  first, then matched, then cut, so a cut cannot separate a secret from the key that marks it and
  a query cannot confirm a redacted value.
  Only message content is searched: not agentd's own prompt, not tool-call arguments, not what a
  provider keeps for itself (thinking). It is a plain scan with no index, of the latest run only;
  a JSON tool result is searched as re-encoded JSON, so a phrase with a quote or a line break in
  it is not found, and a match cut by the end of the previous passage is not counted again.
  Values under secret-looking keys and keychain references are redacted, and so are values that
  follow a secret-looking word or `Bearer` in a note, a passage or the last agent message; after an
  `Authorization` or `Cookie` header the rest of the line is redacted. `auth`, `pwd` and `pass`
  count as secret-looking only as a whole part of a key (`x-auth`, not `author` or `passenger`);
  Azure's `AccountKey`, a presigned URL's `X-Amz-Signature` or `X-Goog-Signature`, and `key` or
  `sig` as a query parameter (`?key=`, `&sig=`) count too, and so does an upper-case environment
  variable ending in `_KEY=` or `_PAT=`; a key may be quoted with `'`, `"`, `%22`, `%27`
  (also encoded twice, `%2522`), `&quot;`, `&apos;`, `&#34;`, `&#39;`, `&#x22;` or `&#x27;`, or end
  a PHP array key (`$a['api_key'] =`); a `:` or `=` may be URL-encoded once or twice, `=>` counts
  too, a list value is hidden to its `]` or the end of its line, text stuck to
  the end of a value is hidden with it, and a value that opens an object
  hides the rest of its line, or the lines up to the first `}` and the rest of that line when the
  `{` ends the line. The password in a URL's
  `user:password@` (even one holding `@`), in a curl command's `-u user:password` and in a mysql,
  mysqldump, mysqladmin or mariadb command's `-ppassword` (quoted or not, up to a `;`, `&` or `|`),
  the value after a flag such as `--password`, `--token`, `--api_key` or `--client-secret` in any
  case, a password told in a sentence ("the password is ...", unless it is
  only lowercase letters, like "incorrect"; an unclosed quote runs to the end of its line), a private key block, and bare GitHub, OpenAI,
  Anthropic, Stripe, Slack, GitLab, npm, AWS and Google tokens and JWTs, found by their shape, are
  redacted too. In JSON, the `value` or `values` next to a secret-looking `name` or `key`, in any
  case (a header list, a parameter store entry), is redacted, a string that is itself JSON is
  redacted as JSON, and a leading byte order mark or `)]}'` line does not stop text from being read
  as JSON. A task's waiting reason, an MCP server's error on its card and in `/mcp`, and the
  emergency stop's reason are scrubbed the same way wherever the chat shows them, the situation block's halt reason included; the waiting and
  stop reasons are scrubbed where the overview reads them, so `agentd status`, `/status`, `/show`
  and the API dashboard show them scrubbed too. Every notification's title and body is scrubbed
  when it is stored, so the phone and the chat card get the same text. This is best effort:
  `pass` or `auth` as a plain word before a colon is taken for a key (`Boarding pass: AB12CD`,
  `--- PASS:`); a capitalised word after "the password is" is redacted; a pair such as
  `{"name":"Max tokens","value":...}` loses its value; so do `SORT_KEY=date` and `PRIMARY_KEY=id`
  after an upper-case `*_KEY=`, and an upper-case `SORT_KEY` as a JSON key or name; an unquoted
  password with a space keeps everything after its first word; a nested object after a
  `{` ending a line closes at its first `}`; prose naming a flag (`use --password carefully`)
  loses the next word; code like `token => token.id` loses what follows `=>`, and `headers[token] = value` its value; a `{` with no `}` hides the
  rest of the text; a mysql password shaped like `1:2` is taken for a docker port and kept, and
  one after an earlier argument with an unclosed quote is kept; a URL
  password with `?` or `#` after an `@` (`u:p@ss?x@h`) keeps its tail; text encoded three times
  passes; a URL password of digits followed by `?` or `#` (`u:123?x@h`) is
  taken for a port and kept; pretty-printed JSON inside plain prose, a lowercase-only password in
  a sentence, a private key body that has only its END line, and tokens of other shapes still pass.
  Delivery to the phone, `GET /notifications`, `agentd notifications`,
  and the chat model's view of a notification, report or question card scrub again. A notification or
  report card, a question card's question and context, a command result, error or notice, the
  agent's replies and the conversation summary are scrubbed again whenever they are read, in any
  case of their field names, so text stored before this scrubbing is shown scrubbed; a question's
  choices, approval and proposal cards and the owner's own messages are shown to the owner as
  stored. Reply text streamed live, before it is stored, is not scrubbed. An action's arguments and
  result, a task's result, a blocked task's cause and a pending approval's arguments are redacted
  the same way as a search passage: by key, in every string and in key names; text that looks like
  JSON but does not decode is withheld behind a marker, there and in the search. Results are paged at about
  12 KB, every result carries the time it was read, and a turn may make at most 20 read calls.
  When a question needs the task's whole context at once ("given everything you saw, why this
  flight?"), `get_task` with `ask` starts a **fork**: a read-only copy of the task's session that
  answers one question and is then not reused; its task, run and copied transcript stay in the
  database under the chat. A fork is a child task of the chat, created by that
  tool call, whose opening messages are what the task's model is shown of its latest run up to its
  last finished step (an agent message whose tool calls are not all answered is left out; steps
  the run has folded into a summary are copied as that summary, as the task's own model sees them), then
  the question, framed by code; the framing tells the fork never to repeat a credential. It has an empty tool allowlist, so it is offered no tool and the
  gateway denies any call it makes (invariant 7); it cannot ask the owner, notify, delegate or
  save state. It only reads the task's run and messages: the working run, its checkpoints and
  its lease are never written, and the task never sees the question. The fork has its own lease,
  run and audit trail, and its model calls are reserved and recorded against the chat's budget,
  not the task's assignment; before it is created the tool estimates the call and refuses, naming
  the amounts, if it would use up the chat's budget. The copy is replayed unchanged, with what
  the provider keeps for itself, so a fork runs only on the model of the run it copies
  (invariant 29): if that model is no longer configured or the chat's `models` policy forbids
  it, the fork is refused, never moved to another model, when its run opens and at every later
  step (after a pause, a policy change or a restart): the engine asks at each model step whether
  the task keeps its model, and a fork's run is then blocked instead of repinned, re-chosen or
  sent to a fallback. A local-only task is therefore forked only on its local model: the
  question is refused before a fork exists when the task's assignment is local-only and the
  model of its run is not local, and again when the fork's run opens. A turn on a cloud model
  gets the withheld note and no fork. The question is text written by the turn's model, so a
  turn on a local model, or on a model that is no longer configured (it may have been local),
  never asks a fork on a cloud model, whether or not it has read local-only work: the call is refused before a fork exists, and again when the fork's run
  opens, against the model of the turn's run at that moment. To ask, the owner starts a new
  conversation and chooses that model there; local-only details are withheld from it. Switching
  the same conversation would carry its earlier messages to that model.
  The turn waits for the fork holding no lease, as a task waits for `ask_owner`, and the fork's
  end wakes it; the fork is an interactive task, so the worker that runs turns runs it too and
  the reply does not wait behind background work. One call makes at most one fork across crashes, a turn at most two, and stopping
  the turn stops its fork. The answer comes back only as that call's tool result: passed through
  the same pattern redaction as other reads, which is best effort here (see Known limits), cut at about 12 KB, labelled as untrusted data, with the task, the model, the time
  of the last copied message and the time it was read. It is never posted as a message and never
  streamed, so it cannot be read as the owner's words, approve or propose anything. A copy
  larger than 360 KB is refused with a pointer to `search`; each question is a new fork.
- **Local-only work** is withheld rather than forcing the chat local: when the turn's model is
  not local, an assignment with `models.local_only` appears only by name and status, in the
  situation block and in every read tool. The stored conversation is filtered the same way when
  it is read for a model (`chat.Service.withheld`): a card of such an assignment, or of a chat
  task that stays on local models, shows its kind, reference, assignment name and status only.
  A slash command, or a reply that code applies to a card, records in the body of its result
  and of the owner's line (`sources`) the assignments its output drew from and the tasks of the
  cards it acted on; a command about no assignment (`/help`, `/model`, `/new`) records an empty
  list, and one that failed before it found its target records nothing. Both messages are
  withheld when a recorded assignment is local-only now, or a recorded task is a chat task that
  stays on local models, and also when nothing was recorded while any assignment is local-only;
  the owner's line then keeps only the command's name and is not offered to
  `forward_owner_message`. The judgement is made at each read, so a job made local-only later is
  covered. Nothing else stored changes, so a local turn and the owner still see all of it. The
  summary task gets the full messages only when it runs on a local model and the conversation is
  held; otherwise it gets what a cloud turn gets, because its summary is
  read by the conversation's later turns. A turn on a local model is shown that work, and its
  reply and the owner's next messages may repeat it, so the conversation is then **held on local
  models** while any assignment (in any status) is local-only: a turn or summary task whose run
  was on, or was resolved to, a local model, and every later turn and summary task of that
  conversation, pass the `local_only` filter on top of the chat's own `models` limits
  (`chat.Service.LocalOnly`, asked by the runner each time it resolves, re-chooses, re-pins or
  falls back). Fallback after an error and a re-pin after a policy edit still happen, among local
  models only; with none available the task is blocked, the conversation says "This conversation
  stays on local models and none is available now", and the next message starts a new turn. A
  model id that is no longer configured counts as local. A started task is judged by its own run,
  so a turn on a cloud model that waits for a decision on a card finishes there. A task a chat
  task starts (a helper from `delegate`, a follow-up from `schedule_followup`; neither is in the
  chat's default policy) belongs to no conversation and is held when the task that started it ran
  on a local model. `/model` with a
  cloud model, or a tier mapped to one, is refused for a held conversation, also while its first
  local turn is open, and so is a task override to a cloud model for one of its turns; a local
  model and `/model auto` are accepted, and a cloud choice stored earlier is skipped. There is no
  override: `/new` starts a conversation that can use a cloud model. With no local-only assignment
  nothing is held. The hold is not stored: it lasts while any assignment is local-only.
  Cancelling, completing or revoking such an assignment keeps it; a policy change that removes
  `local_only` from the last one releases every held conversation at once, and its next turn on a
  cloud model receives the earlier replies and summary. What a held chat task (`LocalOnly`)
  writes through its tools is treated like local-only work for a view that is not local:
  `list_waiting_on_owner` lists its pending draft or unknown-outcome action by kind, ids,
  assignment and expiry only, as it does for a local-only assignment's items (tool, resource and
  arguments are left out); the situation block's "Recent drafts" line gives its decided draft's
  tool and status without the resource; and `pause_assignment` stores "paused from chat" without
  the reason it gave, because the status reason is read by every view with no link to its writer.
  The owner's card for a draft that adds a task, schedule or route says where that work runs
  ("Model today: …", as the new-job card does: every model the job would use, with the tier a
  schedule, route or obligation asks for; "on this machine" only when all of them are local, and
  then whether the job is local-only or may still be read by cloud conversations). A drafted schedule or route may ask
  for a tier (fast, default or strong, refused otherwise when the draft is made); its card names the tier and the model it
  runs on, and approving stores it, so the tasks it makes ask for that tier as one written in the job file does. A draft made by a held task says "Drafted in a
  conversation that stays on local models; its text may quote local-only work." Both lines are
  written by code and come first in the card's text, the warning before the model line, ahead of
  anything the drafting model wrote, so that text cannot imitate them.
- **Responsiveness.** Turns, and the forks they wait for, run at a higher priority, and `serve`
  runs one extra worker that takes only interactive tasks, so a turn never waits behind long work. A message posted in the same
  process wakes it at once; one written by another process is picked up within 200 ms.
- While the emergency stop is on, or the chat is paused or out of budget, messages are still
  stored, no model is called, and the conversation gets one notice saying why and what to run.
- **Cards.** A projector in housekeeping reads the audit log after a saved cursor and writes cards
  into the conversation: approvals (numbered per conversation, with the exact arguments and hash),
  notifications that were not suppressed, blocked tasks, actions with an unknown outcome, finished
  tasks of projects (a top-level task's summary, never a delegated worker's or a responsibility's,
  which reports through `notify`), completed projects, budget pauses, the emergency stop, and MCP servers that need sign-in or failed. It is
  code only, so it works while halted and costs nothing, and replaying it adds no card. A card's
  status is read from its source each time the card is read, so a decided or expired approval never
  looks open. `Away` lists the cards a client has not seen, decisions first.
- **Slash commands** (`/status`, `/show`, `/waiting`, `/approve`, `/reject`, `/pause`, `/resume`,
  `/halt`, `/unhalt`, `/retry`, `/usage`, `/new`, `/help`) are parsed by `internal/chat` for every
  client, never reach a model, and call the same stores the CLI and API call. They work when the
  model is down or the chat is out of budget; during an emergency stop only `/retry` (which
  would start work) is refused. Numbers in `/approve 2` are the card's fixed number in that
  conversation, so a number never shifts to a different item.
- **Proposals.** `propose_assignment`, `propose_policy`, `propose_schedule`, `propose_route`,
  `propose_task`, `propose_resume` and `propose_profile` draft changes; `pause_assignment` acts at once. A draft is
  checked when it is made (valid spec and policy, real tool and skill names, a budget, completion
  criteria for a project), so a bad one comes back to the model as a tool error and never reaches
  the owner. The card says in plain words what the work may do without asking, what needs approval,
  the budget, when it is done and when it runs, with warnings (writes without approval, a budget
  above $20, nothing to start it, criteria only the owner can confirm, a resource with a part that mixes Latin letters with those of any other script except Han, Hiragana, Katakana, Hangul or Bopomofo, as a look-alike name does; not caught are a part written entirely in look-alike letters, look-alikes that are themselves Latin (a dotless i, a small capital), look-alikes from the exempt Chinese, Japanese and Korean scripts (a Han stroke for `l`) and from the Common script (mathematical letters, `ℓ`), while Greek used as a symbol, as in `10kΩ`, is flagged), and for a policy change shows every
  field it changes, model lines first (after a `Model today` line when the models block changed, naming the model of each tier the job's schedules, routes and obligations ask for), a budget of 0 shown as no limit, then budget, budget period and
  tool rate limits, then tool rules, and marks each that widens (`local_only` removed, a model not allowed before, a tool rule under which any resource (or any other resource) gets a looser mode, a higher budget,
  a budget period added or shortened, a rate limit removed, raised or given a shorter window); a changed preference or tier is shown unmarked (invariant 29). The card compares the draft with the policy the job had when the draft was made, so an approved policy draft is refused, and nothing is applied, when that job's policy changed after it (by `agentd policy`, the API, another approved draft or an edit); the owner asks for a new draft. A profile draft replaces the whole profile, so it is refused the same way when the profile changed after the draft. Text a model wrote can add no line to a card, `/show` or the situation block: a string that is one line by nature (a job's name, a title, a description, a resource, a model id, a route or event source and kind, a criterion id, a pause reason) is refused where it enters (a draft's check, and `agentd create`, the API and an edit, which share the spec's validation; a worker's `delegate` and `notify` title; `agentd schedule -title` and `agentd route -title`) if it holds a control character, a line or paragraph separator or a bidi control (a route's match keys and values too). A job's name also cannot start or end with a space or have two in a row; one printed unquoted and compared exactly (a resource, model id, rate-limit key, source, kind or id) also cannot hold an invisible format character (a zero-width space, joiner or direction mark) or any space but one ordinary space between words. Text that may hold line breaks (an objective, a task or schedule instruction) is stored as written and shown on a card only inside quotes, after every line code wrote, with only quotes, backslashes and what could break or reorder a line escaped; resources, sources and kinds are quoted too. `/show`, `/jobs`, `/status`, `/waiting`, `agentd show`, the situation block and a new card's title print stored names, reasons, titles, questions and a task's waiting reason with line breaks, control characters and bidi controls replaced by spaces, so a title stored before it was refused still runs and prints on one line. `agentd notifications` and a task's step notes in `agentd show` print each notification and step on one line the same way, and the outbox flattens a notification title code built from model text (a blocked task's reason, a question) before it stores it; a phone alert's title is sent flattened too, and the chat model reads a notification's or report's text quoted. An `ask_owner` question and a `schedule_followup` reason are flattened this way rather than refused, and the follow-up's instruction keeps the reason as written. `/edit <n> <json>` (or `e` in the terminal) replaces a draft with the owner's
  own version, which takes effect at once, as `agentd create` would. An edited policy applies at once, and the reply lists what it changed with the marks a card shows, compared with the policy just before it applied; `agentd policy` prints the same lines. The reply is a detail of the edited job, so it is withheld from cloud turns while that job is local-only. `/approvals` names a draft by its card's title and number; from the CLI it says the card is in `agentd chat` or the web app. A turn that waits for a
  decision does not hold up the conversation, and when every draft in a turn failed, or a reply
  talks about approving something that does not exist, the thread says so. A turn whose drafts
  failed before one worked says how many failed and the last cause once it waits on that draft, and
  a turn that completes with no reply leaves a notice instead of an empty message.
- **Talking to running work.** `/tell <task or assignment> <text>` gives a task the owner's words:
  a running or ready task reads them at its next step, a task waiting for an event is woken, one
  waiting for an approval reads them after the decision, a blocked one continues through `retry`,
  and a finished one refuses. The chat's `forward_owner_message` passes on only a message a turn
  answers: a command line or a reply to a card cannot be forwarded, because code already handled
  it and its text may be withheld from the turn. **`ask_owner`** lets any assignment whose policy allows it ask a
  question and wait: the call stays open, the task waits with no model calls, and the answer
  (`/answer`, a reply to the question card, `agentd answer`, or the API) becomes the tool result in
  the same run. At most 3 open questions per assignment and 5 a day by default; unanswered
  questions expire after 72 hours (the task continues with its `default`, or with no answer), with
  one reminder halfway. An overdue obligation whose task waits on a question names the question
  instead of starting catch-up work.
- **Streaming.** A turn whose model can stream (Anthropic, Ollama) shows its text as it is written,
  through an in-memory broker to the web app's stream; other tasks never stream. Streamed text is
  never stored: the final message, written once and fenced on the lease, is still the checkpoint,
  and budgeting is unchanged. Once any text has been shown the run does not fall back to another
  model. If an attempt fails after showing text, clients are told to discard it, and the turn's
  next attempt replaces it. A stream that sends nothing for two minutes is ended.
- Housekeeping runs every step even when an earlier one fails, and reports all failures together.

## Known limits

- **Free text is never an approval.** Only buttons, `a`/`r`, slash commands and a direct reply of
  exactly approve/yes/reject/no to a card decide; "yes, send it" in a sentence is an ordinary message.
- **`agentd chat` needs a running `serve`.** It writes the message to the database; nothing answers
  until agentd runs. The terminal shows whole replies; only the web app streams.
- **Small local models draft poorly.** A turn whose drafts all failed, whose drafts failed before
  one worked, that claims a proposal that does not exist, or that ends with no reply gets a notice
  saying so, but the draft itself still depends on the model.

- **Keychain scope.** Secrets (Gmail refresh token, optional Anthropic key) are stored with
  `/usr/bin/security`, which makes that tool their trusted reader. Any process running as the same
  macOS user can read them without a prompt. The keychain protects against other users, not against
  malware running as you. `deploy/provision-user.sh` moves agentd to a dedicated non-admin account
  with owner-only secret files instead ([docs/isolation.md](docs/isolation.md)); it is opt-in.
- **MCP writes without a declared recovery need a person.** An interrupted or failed write to a
  tool that is neither `idempotent` nor `reconcile`d blocks its task until `agentd resolve`.
  `agentd mcp tools` counts these per tool.
- **MCP config changes need a restart**, and tools a server adds while running are recorded for
  review but registered only on the next start.
- **MCP read scope is by argument, not content.** A `resources` list on an MCP tool matches the
  argument the owner named (which channel was asked for), not what comes back. agentd cannot filter
  results it does not understand, so a search-style MCP read with no resource argument is access to
  the whole account and should be `deny` or `approval` unless that is intended. `models.local_only`
  governs which model sees an assignment's data; it does not stop an MCP tool sending data to the
  service behind it.
- **Unconfirmed Gmail sends wait.** A send Gmail never shows in Sent (a lost message, or a lag
  that never ends) stays blocked until a person resolves it. Safer than a duplicate, but it needs
  attention: `agentd status` lists it.
- **Budget overshoot is one call.** Before each model call the runner reserves the provider's
  worst-case cost (prompt bytes / 2 as input tokens, plus the full max-tokens output). A call that
  would not fit waits only while another task's call is in progress (a `reserved` row of a task
  that holds a live lease), because that reservation settles soon. Otherwise one call may start as
  long as spend plus held reservations is under the cap, so the cap can be exceeded by at most that
  one call; at the cap the assignment is paused by budget with the reason. A call that provably
  cost nothing (never sent, or rejected by the provider with a 4xx) is settled at $0 with no usage
  row. Any other call that errors keeps its reservation (status `unknown`) until the budget window
  rolls past it, because the provider may have billed it, and `unknown` counts as spend. A
  server-side fallback to a pricier model is not in the estimate. Ollama reports no cost and
  reserves nothing.
- **In-flight model calls.** An emergency stop does not cancel a model request already in progress;
  its tool calls will not run.
- **Long runs are summarised, not unbounded.** Past 200 KB of request (one threshold for every
  model, measured as JSON, not tokens) the runner makes an extra model call, on the run's own
  model and reserved, recorded and fenced like a step, that writes a summary of the older steps;
  a run that keeps growing is summarised again, each time one more call that folds the previous
  summary in. The newest whole steps that fit in three eighths of the threshold (less when the opening leaves
  less room, but always one whole step) stay in full, and a tool call is never
  separated from its results. With a large opening the view can stay over the threshold by up to
  the opening's size; a summary is then made only when the steps shown in full pass half the
  threshold. The summary is the model's own account of what it read, so a
  detail it left out is no longer in front of the model (it is still stored, and `get_task`'s
  search finds it), and text from a tool result can be carried into it; it is shown as labelled
  data. An owner's note is kept word for word, and so is an `ask_owner` answer: it is shown as a
  message of its own, written by code, with the call it answers. A summary line that starts like
  one of agentd's own lines (the count, a note, a retry note, an answer or the summary label) is
  dropped before the summary is stored, whatever its case, markup, spacing, invisible characters or non-spacing and enclosing marks, and also when
  a part after any control character, line or paragraph separator or bidi control starts like one, or the whole line does (lines are compared without spaces, so "The owners answered…" is dropped too);
  look-alike letters and copies in mid-line are not caught, and the label the summary is shown
  under is the real defence. A single step larger than the threshold is still sent whole, and
  agentd still does not know a local model's context size. A summary that is refused, empty or cut at its length limit is not stored; the attempt is
  retried, and on its last attempt the step runs without a summary (audited as
  `run.compact_skipped`, and no further summary is tried in that attempt). A provider error on the summarising
  call fails the attempt like a failed step (retried, then blocked); there is no fallback model
  for it. The model is shown a count of the tool calls it no longer sees, by tool name, with how
  many of them succeeded (a failure recorded by the gateway, failed or denied, does not; a tool
  that reports its own error inside a successful result counts as succeeded), but not their arguments, so which
  particular message was sent depends on the summary; a repeated
  send is a new action to the gateway. The summarising call is given every stored text as a
  quoted string under labels written by code, and its summary is shown under a label saying the
  owner's words are never inside it, but the summary is still model-written text that a tool
  result can influence. The step limit (20, and the reset by `agentd retry`) is unchanged and a summary is not
  a step. A step at which the run is offered no tools makes no summary, so a fork or a conversation
  summary is never summarised.
  The summarising request is tested only against the scripted model, not a live provider.
- **Forks (asking a task's whole transcript).** agentd does not know a local model's context
  size, so a local server may silently drop the start of a long transcript; the 360 KB cap is
  the only guard. A turn waiting for a fork holds the conversation's next turn until the fork
  ends or the owner stops the turn. A task whose model is no longer configured cannot be forked.
  A turn cancelled with `agentd cancel` rather than Stop leaves its fork to finish at most one
  model call, charged to the chat, with nobody to read the answer. A fork never leaves the model
  its run opened on.
  A fork of a run that has been summarised copies the summary and the steps after it, not the
  folded steps, so it cannot answer from a detail the summary dropped; `search` still reads them.
  A fork reads the task's transcript unredacted, including values `search` and the action view
  hide. Its answer is redacted by pattern only, so a fork can restate a secret in a form no
  pattern matches (spaced out, encoded, described); the code-written instruction not to repeat
  credentials lowers the chance and guarantees nothing. Such a value reaches the chat's model
  and its provider, which may not be the task's, and the turn's stored messages; it cannot
  leave through a tool without an approval card. A conversation on a local model, or a turn
  whose model is no longer configured, cannot ask a task that ran on a cloud model. Local or
  cloud is read from the current configuration by model id.
  A fork offers no tools, so its request does not share a provider's prompt cache with the
  task's own calls. For Anthropic, a history with tool calls and no tools is sent with one
  placeholder tool and `tool_choice: none`; this request shape is tested only against a fake
  server, not yet against the live API.
- **Conversations held on local models.** Local or cloud is read from the current configuration
  by model id, so removing a model id makes every conversation that used it count as local; this
  also affects a cloud model that was renamed. A run that was moved from a local to a cloud model
  by a new choice of model (an owner's override or an escalation) before the hold existed records
  only the cloud model, so those old conversations are not detected; a move by a fallback or a
  re-pin keeps the model the run was resolved to and is detected, except on a run opened before
  that column was added. What a held turn writes through its tools is withheld from cloud turns
  where code can tell who wrote it (see "Local-only work"), with these limits. An approved draft
  carries its text to the model of the work it creates: its card says where that work runs and
  that the draft was made in a held conversation, and the owner decides. The name of a job
  created from an approved draft is shown to every view like any job's name. A held conversation
  can pass the owner's own words to work that runs on a cloud model, with `/tell` or
  `forward_owner_message`: they are the owner's words (invariant 27), copied by code, and the
  model chooses only the target. A pause reason written before held turns stopped storing one
  stays as the job's status reason. A draft card's `Model today` line is computed when the card is
  made; a change to the job's models policy or to the configured models before approval is not
  shown on it. Cards and command results are withheld from a cloud turn and its summary only when they are
  read: summaries and replies written before cards and command results were withheld, or while
  a job was not yet local-only, may still hold its details and are sent to cloud turns and folded
  into later summaries; `/new` starts a conversation without them. A command and its
  result stored before their sources were recorded are withheld from cloud turns while any
  assignment is local-only, whatever they hold. Sources name assignments, not text: the reason
  given to `/halt`, the counts under `/status`, an MCP server's error under `/mcp` and the JSON
  typed after `/edit` for a draft made in a cloud conversation are shown to cloud turns.

## Deliberately not built yet

- Event-source adapters for market data and news (Gmail exists).
- Freshness rules for completion evidence: once a criterion is verified it stays verified.

## Package map

The folders under `internal/` follow the boxes of the design diagram.

| Diagram box | Package | Role |
|---|---|---|
| Chat | `internal/chat` | The owner's conversation: messages, turns as chat tasks, the model's view, summaries, slash commands. |
| Runner, sessions | `internal/runner` | Agent loop, checkpoints (a session is a run), budget checks and auto-resume, model choice per run. The text a step writes next to its tool calls is that step's note (`StepNotes`), stored with the step's message. `compact.go` summarises the older steps of a long run and builds the model's view of it (`View`). |
| | `internal/runner/delegation` | `delegate` and `await_workers`: helper agents as child tasks. |
| | `internal/runner/skills` | Skill registry, loaded from `.md` files. |
| Tasks, Leasing/Locking manager | `internal/tasks` | Durable task queue: atomic claim, leases, transitions, wake-ups. |
| Cron scheduler, Event trigger | `internal/scheduler` | Event inbox, routes with grouping, schedules, `schedule_followup`. |
| Approval Gateway | `internal/gateway` | The only path to side effects: action ledger, policy, approvals, rate limits, reconciliation. |
| | `internal/ask` | `ask_owner`: a task's question to the owner, and its answer. |
| Rules, Permissions | `internal/policy` | Tool rules and limits (spend cap, budget period, rate limits). |
| Projects, Responsibilities | `internal/assignments` | Project and Responsibility: creation, lifecycle, policy, state; the `update_state` tool. |
| | `internal/assignments/outcomes` | Completion criteria evidence and automatic project completion. |
| | `internal/assignments/watchdog` | Obligations: health from evidence, catch-up tasks and escalation. |
| Tools | `internal/tools` | Tool interface and registry, and text helpers (Flat, Scrub). |
| | `internal/tools/gmail` | Gmail tools (search, read, draft, send), inbox watcher, OAuth. |
| | `internal/tools/web` | `web_read`: one public page as text, with an address guard against local and private networks. |
| | `internal/tools/portfolio` | `portfolio_positions`: read-only holdings from an owner-kept snapshot. |
| | `internal/tools/mcp` | MCP servers' tools as agentd tools (stdio and Streamable HTTP, OAuth), definition pinning, supervision, polls, reconciliation. `mcptest` is an in-process fake server for tests. |
| LLM router | `internal/llm` | Provider-neutral model interface; adapters in `llm/anthropic`, `llm/ollama`, and `llm/scripted` for tests. |
| Notifications | `internal/notify` | Notification outbox and the `notify` tool. |
| | `internal/notify/ntfy` | Phone delivery for notifications. |
| Logs | `internal/logs` | The audit log of what agentd decided and did. Transcripts are stored by `runner`, tool calls by `gateway`. |
| State | `internal/state/store` | SQLite open and migrations (`migrations/`), including safe table rebuilds; a build refuses a database with migrations it does not know, and serve stops when one appears. |
| | `internal/state/system` | Emergency stop flag, and the running server's liveness and launch records. |
| | `internal/state/overview` | State, spend, recent activity and next expected action for one assignment. |
| (not in the diagram) | `internal/api` | Authenticated HTTP API, SSE activity stream and the web app. |
| | `internal/app` | Builds every part and connects them; job files and proposals. |
| | `cmd/agentd` | The command line and the terminal chat. |
