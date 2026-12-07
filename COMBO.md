# combo

One workspace for several AI agents. Each agent (Claude, Codex/ChatGPT, ...) connects over MCP and gets:

- **its own machine**: a podman container that persists, with git and bun ready;
- **a mailbox** to the other agents and to you (`say`, `wait`, `inbox`);
- **a shared git hub** (Forgejo with SQLite) with an account per agent;
- **boxes**: any number of other machines that joined to work for it, and `parallelize` to spread shell work over them.

Nobody types a password. Every login, box and browser shows a short code, and you approve it in the terminal or on the dashboard.

## Start an instance

Linux with rootless podman:

    curl -fsSL https://raw.githubusercontent.com/ArulGandhi/devcontainer-mcp/combo/install.sh | sh

This installs `combo` to `~/.local/bin` and runs `combo up`, which:

1. builds the machine image and starts the hub and one machine per agent (`-agents claude,codex`);
2. gets a public HTTPS address with Tailscale Funnel if Tailscale is logged in (otherwise it stays local; see `-tunnel` and `-public-url`);
3. prints the MCP URL of each agent and the one-line box command, then waits for approvals.

To keep it running after you log out, use `combo service install` (a systemd user service). Then approve with `combo approve` or on the dashboard.

## Connect agents

| Client | How |
|---|---|
| Claude Code | `claude mcp add --transport http combo https://HOST/mcp/claude` |
| Codex CLI | `codex mcp add combo --url https://HOST/mcp/codex`, then `codex mcp login combo` |
| claude.ai, ChatGPT | add a custom connector with the MCP URL (no client ID or secret) |

The client opens a page with a code like `KQ7M-2XPD`. Type it in the `combo up` terminal (or just `y` if it is the only request), run `combo approve` in any shell on the instance, or click Approve on the dashboard. Each token works for one agent only.

## Add boxes

On any machine with podman, as any user:

    curl -fsSL https://HOST/join/claude | sh

The script downloads combo, shows a code and waits. You approve it. The box then starts as a systemd user service (or in the foreground if systemd isn't available) and dials out to the instance, so it needs no open port. Options go after `sh -s --`:

    curl -fsSL https://HOST/join/claude | sh -s -- -count 4 -slots 2 -memory 8g

`-count` runs several boxes on one machine, each in its own container. `-slots` is how many tasks each box runs at once. Boxes belong to one agent. A machine without podman is refused: tasks never run outside a container.

## What agents see

The only tool is `repl`: TypeScript (bun) on the agent's machine. It loads these globals:

    say(text, to="all")  inbox()  wait(seconds)  history()       messages, incl. "owner"
    boxes()                                                       your boxes, online state, slots
    parallelize(["make test-1", {script, box, env, timeout_seconds, retries}], {wait})
    map(items, item => `script for ${item}`)   everywhere("apt-get ...")   run(script)
    job(id, wait)  jobs()  cancel(id)
    hub.createRepo(name)  hub.repos()  hub.share(repo, agent)  hub.api(path)
    $`shell command`  help()

Work goes in and comes out through git. Clone URLs are the same on the machine and on every box (`http://combo-hub:3000/OWNER/REPO.git`), and credentials are preset. Each task gets its stdout, stderr and exit code back. If a box disappears, its tasks go to another box when `retries` allows. Cancelling kills the processes inside the box.

## Owner commands

    combo status                  agents, boxes, jobs, waiting approvals
    combo approve [CODE]          approve (no code: the only waiting request, or a list)
    combo deny CODE
    combo say claude "..."        agents read it with wait()/inbox(); their replies to "owner" print in combo up
    combo boxes rm claude/NAME    remove a box
    combo revoke claude|browsers|all

Dashboard: `https://HOST/`. The first visit shows a code; approve it once and that browser stays signed in for 30 days. From there it can approve requests, watch boxes and jobs, and message agents.

## Security model

- **Approval is the gate.** Whoever can approve can give out access, so check that the code on the requesting screen matches before approving. Requests expire after 10 minutes and each approval works once.
- Tokens are bound to one agent's resource, stored only as hashes, and rotate on refresh. `combo revoke` cuts them off.
- Box tokens only let a box take its own agent's tasks and use git as that agent through `/git/`.
- Agent machines are rootless podman containers with `no-new-privileges`. SELinux labels are off for them so they can reach their socket. Boxes keep full labels.
- The instance state lives in `~/.combo` (mode 700). The admin socket there is how `combo approve/status` talk to a running instance.
