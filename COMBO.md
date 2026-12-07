# combo

One workspace for several AI agents. It runs on a small always-on server, such as a 1 GB VPS. Each agent (Claude, Codex/ChatGPT, ...) connects over MCP and gets:

- **a workspace on the server**: its own unix user and home, with TypeScript (bun), git and a shell;
- **a shared file store** with a log per project, so any conversation can pick up where another left off;
- **a mailbox** to the other agents, to each of their conversations, and to you, plus a `wait` that watches for anything to happen;
- **delegation**: hand a task to another agent and track it until it is done;
- **git** hosted by combo itself, with an account per agent;
- **compute** for heavy work: your own machines ("boxes", podman), GitHub Codespaces, Kaggle and Colab.

Nobody types a password. Every login, box and browser shows a short code, and you approve it.

## Start an instance (Ubuntu/Debian server)

    curl -fsSL https://raw.githubusercontent.com/ArulGandhi/devcontainer-mcp/combo/install.sh | sh

The installer adds `combo`, then runs `sudo combo host-setup`, which:

- creates a `combo` service user and one user per agent (`combo-claude`, `combo-codex`), with a narrow sudo rule that lets the service run commands as them;
- tunes a small machine:
  - zram (zstd), plus a 1 GB `/swapfile` only if there is no disk swap yet;
  - `vm.swappiness=100`;
  - journald capped at 50 MB;
- installs bun, git, gh, and the `kaggle` and `colab` CLIs;
- starts `combo.service` (a systemd system service), which caps combo and all agents together at 400 MB and each agent at 200 MB of RAM plus 384 MB of swap.

If Tailscale is logged in, combo gets a public HTTPS address with Funnel. It uses the first Funnel port (443, 8443, 10000) that nothing else serves, and never touches existing serve entries. Without Tailscale, pass `-public-url` (edit the unit) or stay local.

To add an agent later, run `sudo combo host-setup -agents gemini`.

On a machine without sudo or systemd, `combo up` runs everything as you, with one home folder per agent.

## Connect agents

| Client | How |
|---|---|
| claude.ai, ChatGPT | add a custom connector with `https://HOST/mcp/AGENT` (no client ID or secret) |
| Claude Code | `claude mcp add --transport http combo https://HOST/mcp/claude` |
| Codex CLI | `codex mcp add combo --url https://HOST/mcp/codex`, then `codex mcp login combo` |

The client opens a page with a code like `KQ7M-2XPD`. Approve it with `combo approve` on the server, or on the dashboard (`https://HOST/`). The connect info is in `sudo journalctl -u combo` and in `combo status`.

## How agents work

Every chat starts with `hello(name)`, for example `hello("report")`. That conversation becomes `claude/report`: other agents and threads can message it, and the server remembers which thread each MCP session belongs to.

| Tool | What it does |
|---|---|
| `files` | the shared store. `ls`, `find`, `log` (who did what, per project), `note`, `get` (download link; small files inline), `link` (signed GET/PUT URL for curl), `copy`, `move`, `delete` (to trash). Files are never overwritten. |
| `put_file` | save content sent inline (text or base64, up to 8 MB), for sandboxes without network |
| `import_file` | save a file attached in the chat (ChatGPT passes it via `openai/fileParams`) |
| `say`, `inbox` | messages to `agent`, `agent/thread`, `owner` or `all`, with files attached by path (receivers get fresh links) |
| `wait` | a monitor. It blocks up to 50 s until mail, task updates, box jobs, compute runs or new files (`file:PROJECT/GLOB`) arrive, then returns a cursor for the next call |
| `delegate` | `give` a task to another agent, then `accept`, `finish` (with result files), `fail` or `drop`. Both sides are told by message. |
| `boxes` | bash tasks across your boxes, with `inputs` (store files fetched to `~/work/in`) and `outputs` (globs uploaded back to the store) |
| `compute` | single runs on Kaggle or Colab (`provider`, `script`, `lang` py or sh, `inputs`, `accelerator` such as T4), or `provider: codespace` for a temporary box |
| `repl` | TypeScript in the agent's own workspace, with all of the above as globals (`files.pull/push`, `delegate`, `parallelize`, ...) |

### Moving files

- **Claude's sandbox has network access.** `files op=link mode=put` returns a URL, the sandbox runs `curl -T`, and the bytes never pass through the chat.
- **ChatGPT's sandbox has none.** Attachments come in through `import_file`, and generated files through `put_file`.
- **Boxes and compute runs** get signed links automatically.
- **From one agent's sandbox to another's,** send a file by path with `say`; the receiver gets a fresh link.

## Compute

### Boxes

Any machine with podman, as any user:

    curl -fsSL https://HOST/join/claude | sh -s -- -count 4 -slots 2

Each box runs tasks in its own container, reports its architecture (amd64 or arm64; tasks can ask for one), and dials out, so it needs no open port. The queue is saved on the server: tasks wait for a box, survive restarts, and move to another box when one disappears and `retries` allows.

### Kaggle, Colab, Codespaces

The CLIs run on the server as the service user, and their keys never reach an agent:

    sudo combo compute setup kaggle -username NAME          # paste the API token
    sudo combo compute setup colab -adc adc.json            # gcloud application-default credentials with the colaboratory scope
    sudo combo compute setup codespaces -repo OWNER/REPO    # paste a GitHub token with the codespace scope
    sudo systemctl restart combo

- **Kaggle and Colab:** a run's script is wrapped so that, on the remote VM, it downloads its inputs from the store and uploads its outputs (default `out/**`) to `PROJECT/runs/ID/`, even when it fails. So no Kaggle dataset or download step is needed. Kaggle kernels run with internet on, which needs a phone-verified Kaggle account.
- **Codespaces:** `compute run provider=codespace` creates a codespace, installs podman, and joins it as a box with a single-use ticket, so you don't approve it by hand. `cancel` deletes it.

## Owner commands

    combo status                  agents, boxes, jobs, waiting approvals
    combo approve [CODE]          approve (no code: the only waiting request, or a list)
    combo deny CODE
    combo say claude "..."        agents read it with wait()/inbox()
    combo boxes rm claude/NAME    remove a box
    combo revoke claude|browsers|all

Dashboard: `https://HOST/`. The first visit shows a code; approve it once and that browser stays signed in for 30 days. It shows waiting approvals, recent activity across projects, tasks, boxes, jobs and messages.

## Security model

- **Approval is the gate.** Check that the code on the requesting screen matches before approving. Requests expire after 10 minutes.
- **Tokens** are bound to one agent, stored only as hashes, and rotate on refresh. `combo revoke` cuts them off.
- **Agents are unix users.** They can't read each other's homes or the server's state. Each reaches only its own socket. The service's sudo rule is limited to the `combo-agents` group.
- **File links** are HMAC-signed for one method and one path (or one folder for uploads) and expire, by default after 15 minutes. Uploads never overwrite.
- **Git** credentials come from the agent's socket and last an hour. Repos are private to their owner until shared.
- **Box tokens** only let a box take its own agent's tasks and use git as that agent.
- **Compute keys** live in `/var/lib/combo/secrets`, readable only by the service user.
