// combo prelude: loaded before every repl run. Everything here is a global.
// Talks to the combo server over /run/combo/api.sock, which only this agent's machine can reach.

const SOCK = "/run/combo/api.sock";

async function api(path: string, body?: unknown): Promise<any> {
  const init: any = { unix: SOCK, method: body === undefined ? "GET" : "POST" };
  if (body !== undefined) {
    init.body = JSON.stringify(body);
    init.headers = { "content-type": "application/json" };
  }
  const r = await fetch("http://combo" + path, init);
  const text = await r.text();
  const data = text ? JSON.parse(text) : null;
  if (!r.ok) throw new Error(`combo ${path}: ${data?.error ?? r.status}`);
  return data;
}

const info = await api("/whoami");
const HUB = "http://combo-hub:3000";
let hubToken = "";
try { hubToken = (await Bun.file(`${process.env.HOME}/.config/combo/hub-token`).text()).trim(); } catch {}

async function hubApi(path: string, init: RequestInit = {}): Promise<any> {
  const r = await fetch(`${HUB}/api/v1${path}`, {
    ...init,
    headers: { authorization: `token ${hubToken}`, "content-type": "application/json", ...(init.headers ?? {}) },
  });
  const t = await r.text();
  if (!r.ok) throw new Error(`hub ${r.status}: ${t}`);
  return t ? JSON.parse(t) : null;
}

type Spec = { script: string; box?: string; env?: Record<string, string>; timeout_seconds?: number; retries?: number; label?: string };
type TaskInput = string | Spec;
const toSpec = (t: TaskInput, o: any = {}): Spec => {
  const s: Spec = typeof t === "string" ? { script: t } : { ...t };
  if (o.timeout && !s.timeout_seconds) s.timeout_seconds = o.timeout;
  if (o.retries !== undefined && s.retries === undefined) s.retries = o.retries;
  if (o.env) s.env = { ...o.env, ...(s.env ?? {}) };
  if (o.box && !s.box) s.box = o.box;
  return s;
};

const clip = (s: string | undefined, n = 4000) => (s && s.length > n ? s.slice(0, n / 2) + `\n…[${s.length - n} chars cut; full text via job(id)]…\n` + s.slice(-n / 2) : s ?? "");

function summarize(job: string, tasks: any[], full = false) {
  const counts: Record<string, number> = {};
  for (const t of tasks) counts[t.state] = (counts[t.state] ?? 0) + 1;
  const finished = tasks.every((t) => ["done", "failed", "cancelled"].includes(t.state));
  const ok = tasks.every((t) => t.state === "done" && t.exit_code === 0);
  const view = tasks.map((t) => {
    const v: any = { id: t.id, state: t.state, box: t.box };
    if (t.label) v.label = t.label;
    if (t.state === "done" || t.state === "failed") {
      v.exit_code = t.exit_code;
      v.stdout = full ? t.stdout : clip(t.stdout);
      if (t.stderr) v.stderr = full ? t.stderr : clip(t.stderr);
    }
    if (t.error) v.error = t.error;
    if (t.attempts > 1) v.attempts = t.attempts;
    return v;
  });
  const next = finished ? undefined : `not finished yet: call job("${job}") to wait more, cancel("${job}") to stop`;
  return { job, finished, ok, counts, ...(next ? { next } : {}), tasks: view };
}

async function needBoxes() {
  const bs = await api("/boxes");
  if (!bs.some((b: any) => b.online)) {
    throw new Error(`you have no online boxes. Ask the owner to add one by running on any machine with podman:\n  ${info.join_cmd}`);
  }
  return bs;
}

const g = globalThis as any;
Object.assign(g, {
  me: info.me as string,
  agents: info.agents as string[],
  peers: (info.agents as string[]).filter((a) => a !== info.me),
  $: Bun.$,
  sh: Bun.$,

  /** Message another agent (or "all"). */
  say: (text: string, to = "all") => api("/say", { to, text }),
  /** Unread messages, without waiting. */
  inbox: () => api("/inbox"),
  /** Block until a message arrives or `seconds` pass (default 25). [] means nothing came. */
  wait: (seconds = 25) => api("/wait", { seconds }),
  /** How many unread messages each agent has. */
  pending: () => api("/pending"),

  /** Your boxes: remote machines that joined to work for you. */
  boxes: () => api("/boxes"),
  /** Spread shell tasks over your boxes. Waits up to opts.wait seconds (default 25) and returns what finished.
   *  Each task: a script string, or {script, box, env, timeout_seconds, retries, label}. */
  parallelize: async (tasks: TaskInput[], opts: { wait?: number; timeout?: number; retries?: number; env?: Record<string, string>; box?: string } = {}) => {
    await needBoxes();
    const { job } = await api("/jobs", { tasks: tasks.map((t) => toSpec(t, opts)) });
    return summarize(job, await api(`/jobs/${job}?wait=${opts.wait ?? 25}`));
  },
  /** Run one shell task on a box (any free one unless opts.box) and wait for it. */
  run: async (script: string, opts: { box?: string; wait?: number; timeout?: number; env?: Record<string, string>; retries?: number } = {}) => {
    await needBoxes();
    const { job } = await api("/jobs", { tasks: [toSpec(script, opts)] });
    const [t] = await api(`/jobs/${job}?wait=${opts.wait ?? 25}`);
    return t;
  },
  /** A job's tasks; waits up to `wait` seconds for it to finish. */
  job: async (id: string, wait = 25, o: { full?: boolean } = {}) => summarize(id, await api(`/jobs/${id}?wait=${wait}`), o.full),
  /** One task per item: fn(item, i) returns the script (or a spec). Labels each task with the item. */
  map: async <T,>(items: T[], fn: (item: T, i: number) => TaskInput, opts: any = {}) => {
    await needBoxes();
    const specs = items.map((it, i) => {
      const s = toSpec(fn(it, i), opts);
      s.label ??= typeof it === "string" ? it : JSON.stringify(it).slice(0, 80);
      return s;
    });
    const { job } = await api("/jobs", { tasks: specs });
    return summarize(job, await api(`/jobs/${job}?wait=${opts.wait ?? 25}`));
  },
  /** Run the same script once on every online box (setup, installs, cache warm-up). */
  everywhere: async (script: string, opts: any = {}) => {
    const bs = (await needBoxes()).filter((b: any) => b.online);
    const { job } = await api("/jobs", { tasks: bs.map((b: any) => ({ ...toSpec(script, opts), box: b.name, label: b.name })) });
    return summarize(job, await api(`/jobs/${job}?wait=${opts.wait ?? 60}`));
  },
  /** Recent messages you sent or received (default 50). */
  history: (n = 50) => api(`/history?n=${n}`),
  /** Your jobs with task counts by state. */
  jobs: () => api("/jobs"),
  /** Cancel a job or a single task; running ones are killed on their box. */
  cancel: (id: string) => api(`/jobs/${id}/cancel`, {}),

  hub: {
    url: HUB,
    api: hubApi,
    /** Create a repo under your hub account; returns its clone URL (works here and on your boxes). */
    createRepo: async (name: string, o: { private?: boolean } = {}) => {
      const r = await hubApi("/user/repos", { method: "POST", body: JSON.stringify({ name, private: o.private ?? false, auto_init: true, default_branch: "main" }) });
      return `${HUB}/${r.full_name}.git`;
    },
    /** Every repo on the hub you can see, as clone URLs. */
    repos: async () => (await hubApi("/repos/search?limit=50")).data.map((r: any) => `${HUB}/${r.full_name}.git`),
    /** Give another agent write access to one of your repos. */
    share: (repo: string, agent: string) => hubApi(`/repos/${info.me}/${repo}/collaborators/${agent}`, { method: "PUT", body: JSON.stringify({ permission: "write" }) }),
  },

  /** One-screen reminder of everything above. */
  help: () => HELP,
});

const HELP = `globals: me, agents, peers
  $\`cmd\` / sh\`cmd\`        Bun shell on your machine (cwd ~/work persists)
  say(text, to="all")      message agents; inbox(); wait(seconds=25); pending()
  boxes()                  your remote boxes
  parallelize(tasks, {wait, timeout, retries, env, box})  shell tasks over your boxes
  map(items, (item, i) => script, opts)   one task per item, labelled
  everywhere(script)       once on every online box (setup)
  run(script, {box, wait}) one task;  job(id, wait, {full}); jobs(); cancel(id)
  history(n)               recent messages to and from you
  hub.createRepo(name) hub.repos() hub.share(repo, agent) hub.api(path, init)
Move work between your machine and boxes with git through the hub (same clone URLs everywhere).`;
