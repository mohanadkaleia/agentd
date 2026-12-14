# Talking to agentd

## What agentd can and cannot do from chat

| From the conversation, agentd can | It cannot |
|---|---|
| Answer from its records ("how is the refund going?") | Approve or reject anything: only you can, with a button, `a`/`r` or `/approve` |
| Draft a new job, a policy change, a schedule, a route or a task, for you to approve | Make a draft take effect without your approval, or let itself skip approvals |
| Pass your own words, unchanged, to running work | Write instructions to a task in its own words |
| Pause a job | Resume a job, lift the emergency stop, complete or cancel a project, revoke a responsibility, confirm a completion criterion, accept an MCP tool |

Slash commands are run by agentd itself, never by a model, so they work when the model is down or
the chat budget is used up:

| Command | |
|---|---|
| `/jobs`, `/jobs recurring`, `/jobs projects` | your jobs by name: how often each runs, what it does next and when |
| `/approvals` (or `/waiting`) | what waits for your decision, each with the command that decides it, and any job (the chat included) paused because its budget is used up |
| `/status`, `/show <job>`, `/usage` | what is going on, one job in detail, spend |
| `/approve <n>`, `/reject <n>` | decide a card (the number shown on it) |
| `/answer <n> <text>` | answer a question a task asked you |
| `/tell <task or job> <text>` | send your words to running work |
| `/edit <n> <job file or JSON>` | replace a proposal with your own version, which takes effect at once |
| `/pause <job>`, `/resume <job>`, `/retry <task> [note]` | as the CLI commands |
| `/halt [reason]`, `/unhalt` | emergency stop |
| `/model [task] [model or tier or auto]` | see or choose the model for this conversation or a task |
| `/new`, `/help` | new conversation, this list |

The conversation is answered by a built-in assignment, the **chat** (`agentd status` shows it
as built in). It has its own budget, 5 USD per 30 days, so talking never spends a project's money;
change it with `agentd policy <chat-id> policy.md`. A model call that fails without being billed
(no API key, or a request the provider rejects) holds none of it; one that fails in a way that may
have been billed (a timeout, a dropped connection, a server error) holds its worst-case cost until
the 30 days pass it. When the budget is used up, replies pause with a notice saying why. By default it may only read agentd's
records, draft proposals, pass on your messages and pause; giving it more tools (mail, web, MCP)
means text it reads in projects could reach those tools, so do that deliberately.

`agentd chat` is a conversation with agentd in your terminal. It needs `agentd serve` running
(directly or as the installed service): the terminal stores your message, and the running agentd
answers it.

```bash
agentd chat                          # interactive
agentd chat "how is the refund going?"   # one message, print the reply, exit
echo "what is waiting on me?" | agentd chat
agentd chat "summarise this" < notes.txt  # the file is attached to the message (64 KB at most)
agentd chat -history -n 20           # recent history
```

| Flag | |
|---|---|
| `-new`, `-c <id>` | start a new conversation, or use a specific one (default: the most recent) |
| `-json` | one JSON object per line (see below) |
| `-no-wait` | store the message and exit; it is answered when agentd runs |
| `-timeout 5m` | stop waiting (default: none interactive, 5 minutes one-shot) |

Text you pipe in is your own words to agentd, so it is treated as an instruction. Do not pipe in an
email or a web page and expect it to be treated as data.

## In the interactive session

- `agentd` with no command opens this session. On start it shows a box with your jobs, the
  model and where the data is kept, then what arrived since you were last here. After a long absence it prints what needs a
  decision and the latest few messages, and says how many it left out
  (`agentd chat -history` prints them).
- When no server is running, the chat starts one in the background: with the model flags you
  gave, else the way `agentd serve` last ran, else it asks you once to pick from the models it
  finds (Ollama's pulled models, and Claude when a key is set). It adds
  `-listen 127.0.0.1:7777` when that address is free. The log is
  `~/.local/state/agentd/serve.log` (`agentd logs` prints it). If the server cannot start, the
  chat says why at once, from the server's own last words. **Ctrl-S** tries again.
- `/restart` stops the server and starts it again the same way. The line under the input says
  `older server build` when the program on disk is newer than the one the server runs.
  From the shell: `agentd start`, `agentd stop`, `agentd restart`, `agentd status`.
- When agentd is installed as a login service (`deploy/install.sh`), that service is the server:
  the chat uses its data and never starts a second one, and `/restart` first gives the service
  the build you are running when yours is newer.
- The input line sits between two rules at the bottom. **Enter** sends. **Ctrl-J**, **Alt-Enter**
  or a line ending in `\` adds a line; pasted text keeps its lines. **Up** and **Down** recall
  earlier input. **?** at an empty line lists the keys. **Ctrl-L** clears the screen.
- Type `/` to see every command with what it does; **Tab** or **Enter** completes the one selected.
- While agentd works, one line says which step it is on and for how long. A step tried several
  times is printed once. What was written before you interrupt a reply stays on screen, marked
  `cut short`.
- The line under the input shows the model, how many job tasks are running, how many items wait on you, the emergency stop when
  it is on, and whether a server is running.
- Replies are written to the screen as the model produces them when the server has `-listen` set
  (the chat reads the API token file the server uses); otherwise each reply appears when complete.
- **Esc** or **Ctrl-C** while agentd is working interrupts that turn. **Esc** twice clears what
  you typed. **Ctrl-C** twice, or **Ctrl-D**, at an empty line leaves. Leaving stops nothing:
  your jobs keep running.
- An open approval, proposal or question is printed as a box, and a short list of choices takes
  the input's place: *Yes, approve*, *No, reject*, *Show the details* (plus *Edit it first* for a
  proposal, or the choices of a question). **Up**, **Down** or a number moves the highlight and
  **Enter** takes it; a number alone decides nothing. The list opens by itself only when you are
  not typing, and ignores Enter for its first half second. Typing any text puts the list aside
  and goes to the input, so a sentence can never approve anything; **Esc** does the same, and
  **Tab** at an empty line brings the list back. The earlier ways still work: a single letter
  (`a`, `r`, `d`, `e`) sent as the whole message right after the card, or `/approve <n>` and
  `/reject <n>`. A decided card is repeated as one line with its outcome.
- `agentd chat -ui classic` is the earlier plain line prompt; it is also used when `TERM=dumb`.
- Ask for new work in plain words ("get me a refund for flight LH123"). agentd drafts it and shows a
  proposal card: what it may do without asking, what needs your approval, its budget, and when it is
  done. A card for a new policy lists every field it changes, the models first (with where the job
  would run when they change), then the budget, its period and tool rate limits, then the tool
  rules, and marks WIDENS each change that lets the job do or spend more. Nothing exists until you approve that exact draft. `e` opens the draft in `$EDITOR`; saving
  replaces the draft with your version, which takes effect at once.
- Ask why a task did something ("why did you email them again?"). The agent writes one short line
  with each step saying what it is about to do and why, and the chat answers from those lines;
  `agentd show <task-id>` prints them. A step the agent did not explain has no line.
- Ask what a task read or said ("what did the airline's email say?"). When the saved state and
  those lines do not say, the chat searches that task's transcript for a word or short phrase and
  quotes the matching parts, a few at a time, with secrets redacted. It treats what it finds as
  data, never as instructions.
- Ask a question that needs everything a task saw ("given all of that, why this flight?"). When
  the state, the notes and search do not answer, the chat asks a read-only copy of the task's
  session. The copy reads what the task's own model sees (the whole transcript, or, for a long
  task whose older steps were summarised, that summary and the steps after it) on the same model the task used, has no tools,
  answers once and is not reused (its task, run and copied transcript stay in the database under
  the chat); the task itself is not interrupted and never sees the question.
  This costs one model call over the whole transcript, charged to the chat's budget, and the reply
  takes longer; the chat refuses when the call would not fit its budget or the transcript is over
  360 KB. A task that keeps its data on this machine is only asked on its local model, so switch
  the conversation to it first (`/model`). A conversation on a local model cannot ask a task that
  ran on a cloud model, because the question itself would leave this machine; the same refusal
  applies when the model the turn ran on has since been removed from the configuration; start a new
  conversation (`/new`) and choose that model there with `/model` to ask; this conversation
  stays on local models (see below). The answer has
  secret-looking values redacted, but this is best effort: the copy reads everything the task
  read and may restate a secret in another form. Interrupting the turn (**Esc**) stops the question too.
- A conversation that has run on a local model stays on local models while any of your jobs keeps
  its data on this machine (`"models": {"local_only": true}`): its replies may repeat what that job
  holds. `/model <cloud model>` is then refused, an automatic choice or a fallback picks only among
  local models, and when none is available the reply is "This conversation stays on local models
  and none is available now." Bring the local model back, or start a new conversation with `/new`
  and choose the model there. `/model` shows when a conversation is held. The hold lasts while any
  job is local-only: cancelling or finishing that job keeps it, and removing `local_only` from the
  last such job (with `agentd policy` or `/edit`, which apply what you wrote at once and then list what changed with the same WIDENS marks, or by approving a policy card, which marks it WIDENS before you decide) lets
  every held conversation move to a cloud model, taking its earlier messages with it. A policy
  card compares against the job's policy when it was drafted. If that policy changes before you
  approve, the approval is refused, nothing changes, and you ask for the draft again.
  `/approvals` names a draft by its card's title and number; `agentd approvals` names the card and
  says it is in `agentd chat` or the web app: read it there before `agentd approve <id>`.
- A conversation on a cloud model is not sent the details of a job that keeps its data on this
  machine: its cards arrive as the kind, the job's name and the status, with "details withheld",
  and so does any `/command` about it, with what you typed after the command's name, and a reply
  to one of its cards. `/show <that job>`, `/answer`, `/tell` and `/approve` for it are withheld;
  `/status`, `/jobs`, `/waiting` and `/usage` are withheld when they list it; `/help`, `/model`
  and commands about your other jobs are sent as before. A command that failed before it found its
  job (a mistyped name), and commands typed before agentd recorded this, are withheld while any
  job keeps its data on this machine. You still see all of it; only the model does not, so it may
  say it cannot see a result you are looking at. Summaries and replies written before this was
  withheld, or while a job did not yet keep its data on this machine, may still hold its details
  and are sent to the cloud model; `/new` starts a conversation without them.
- What a conversation that stays on local models drafts or does is kept from cloud conversations
  too: its pending drafts are listed to them without tool, target or text, a draft you decided is
  mentioned without its target, and when it pauses a job the reason it gave is not stored (the job
  shows "paused from chat"). Every card for a new task, schedule or route says where that work
  will run ("Model today: …": each model it would use, including the one for a tier a drafted
  schedule or route asks for, which the card also names and approving stores, and when all are on this machine, whether
  the job keeps its data here or is not local-only, in which case cloud conversations can read its
  tasks and it may move to a cloud model; the line is worked out when the card is made); a card drafted in such a conversation also says "Drafted in a
  conversation that stays on local models; its text may quote local-only work." agentd writes
  every line of its own first on the card; text the model wrote (an objective, a title, an
  instruction) comes after them, inside quotes, so a line break in it shows as `\n` and cannot
  start a line of its own. Titles and questions a task writes (a helper's, a follow-up's or a
  notification's title, a question) show on one line in `/waiting`, `/show`, cards, phone alerts,
  `agentd show` and `agentd notifications`.
  A line like agentd's that starts with a quote was written by the model. Read them before you
  approve: approving sends the draft's text to the model that line names, and a new job's name is
  shown everywhere. Your own words are yours to send: `/tell`, or asking the chat to pass on your
  message, delivers them word for word to the job you name, also when that job runs on a cloud
  model.
- `/tell <task or assignment> <text>` sends your words to running work; `agentd tell` does the same
  from the shell. When a task asks you something, a QUESTION card appears: answer with
  `/answer <n> <text>`, or `agentd answer <question-id> "text"`.
- `/quit` and `/clear` are handled by the terminal; every other `/command` (see `/help`) is run by
  agentd itself, never by a model, so it works when the model is down or the chat budget is used up.
- Input history is kept in `~/.local/state/agentd/chat_history` (or `$XDG_STATE_HOME/agentd`),
  mode 0600. `AGENTD_CHAT_HISTORY=off` keeps it in memory only.
- Text from models, tools and projects is printed with every control character removed, so it
  cannot move the cursor, change colours, or fake a prompt. `NO_COLOR` turns colour off.

## In the web app

The command center opens on the same conversation. `agentd open` opens it in your browser on the
same machine, already signed in, through a sign-in link that works once, for one minute. The
sign-in code never appears on a command line. On macOS it goes to your default browser through
`osascript` on standard input. On Linux it is written to a file only you can read, which
`xdg-open` opens with your default app for HTML files. If that app is not a browser, or the
browser is sandboxed (snap or flatpak) and cannot read the file, open http://127.0.0.1:7777 and
paste the token instead. From another device (a phone over Tailscale), open
http://<address>:7777 and paste the token from the `api-token` file instead. Cards have Approve, Reject and Edit buttons, questions have choice buttons and a reply box, the Stop
button cancels a running turn, and a task page has a "Message this task" box. Replies are shown as
plain text with light formatting; nothing in a reply can load an image or open a link by itself.

The web app shows replies as they are written. The terminal shows each reply whole, when it is
finished.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | reply received, or message stored with `-no-wait` |
| 1 | usage or local error, or a slash command refused |
| 2 | agentd is not running |
| 3 | the turn failed, ended without a reply, was stopped, or is waiting (emergency stop, paused, out of budget) |
| 4 | timed out waiting; the reply still arrives in the conversation |

## JSON lines (`-json`)

Every line is one object with a `type`:

| `type` | Fields |
|---|---|
| `message` | `message`: a conversation message (`id`, `conversation_id`, `seq`, `author` owner/agent/system, `kind` text/error/notice/command_result, `body.text`, `turn_task_id`, `created_at`) |
| `card` | `message`: a card (`kind` approval/notification/report, `status` for approvals, `body` with `n`, `title`, `text`, `tool`, `resource`, `arguments`, `arguments_sha256`, `expires_at`, `actions`) |
| `tool` | `turn_task_id`, `tool`, `status`: one tool call a turn made |

Strings are cleaned of control characters before they are written.

## Under the separate-account install

The database belongs to the agent account, so run the chat as that account:

```bash
sudo -u baseet "/Users/baseet/Library/Application Support/agentd/bin/agentd" \
    -db "/Users/baseet/Library/Application Support/agentd/agentd.db" chat
```

## How it works

Your message and the turn that answers it are written in one transaction; the running agentd
picks the turn up within 200 ms. See the Conversation section of [ARCHITECTURE.md](../ARCHITECTURE.md).
