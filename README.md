# agentd

A personal AI agent that keeps working in the background. You give it a job; it does the work,
waits when it has to, survives crashes, and asks you before anything risky.

## Start

You need [Go](https://go.dev/dl/) and a model: [Ollama](https://ollama.com) (free, local) or a
Claude API key.

```bash
git clone https://github.com/mohanadkaleia/agentd.git
cd agentd
make install              # builds agentd into ~/.local/bin
ollama pull qwen2.5:7b    # or: export ANTHROPIC_API_KEY=...
agentd                    # opens the chat and starts the agent
```

## Use

Tell it what you want:

> Every morning, read https://go.dev/blog and tell me if there is a new post.

It shows you the plan. Nothing runs until you approve it.

```bash
agentd open        # the same chat in your browser
agentd jobs        # what is running
agentd approvals   # what waits for you
agentd help        # everything else
```

## Which model

| Your computer | Model |
|---|---|
| 8–16 GB memory | `qwen2.5:7b`: runs jobs; write the jobs yourself ([example](docs/examples/first-job.md)) |
| 32 GB+ memory | `qwen3.5:27b`: also writes jobs from what you say |
| any | Claude: fastest and best, costs money |

## More

- [docs/guide.md](docs/guide.md): every feature, troubleshooting, running it as a Mac service
- [docs/chat.md](docs/chat.md): the chat, the web app and your phone
- [docs/mcp.md](docs/mcp.md): connect Slack, Google Workspace and other tools
- [ARCHITECTURE.md](ARCHITECTURE.md): how it works and the safety rules
