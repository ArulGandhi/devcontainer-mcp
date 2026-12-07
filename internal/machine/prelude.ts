// combo prelude: loaded before every repl run. Everything here is a global.
// Talks to the combo server over the agent's own unix socket, which only this agent's user can reach.

const SOCK = process.env.COMBO_SOCK ?? "/run/combo/api.sock";

const thread = () => process.env.COMBO_THREAD || "main";

// The owner's logins (GH_TOKEN, KAGGLE_*, GOOGLE_APPLICATION_CREDENTIALS for colab --auth adc), private to this agent.
try {
  const env = await Bun.file(`${process.env.HOME}/.config/combo/secrets.env`).text();
  for (const line of env.split("\n")) {
    const m = line.match(/^([A-Za-z_][A-Za-z0-9_]*)=(.*)$/);
    if (m && process.env[m[1]] === undefined) process.env[m[1]] = m[2];
  }
} catch {}

async function api(path: string, body?: unknown): Promise<any> {
  const init: any = { unix: SOCK, method: body === undefined ? "GET" : "POST", headers: { "x-combo-thread": thread() } };
  if (body !== undefined) {
    init.body = JSON.stringify(body);
    init.headers["content-type"] = "application/json";
  }
  const r = await fetch("http://combo" + path, init);
  const text = await r.text();
  const data = text ? JSON.parse(text) : null;
  if (!r.ok) throw new Error(`combo ${path}: ${data?.error ?? r.status}`);
  return data;
}

const info = await api("/whoami");
const HUB: string = info.git_url;
type Spec = { script: string; box?: string; env?: Record<string, string>; timeout_seconds?: number; retries?: number; label?: string;
  arch?: "amd64" | "arm64"; inputs?: string[]; outputs?: string[]; output_dir?: string };
type TaskInput = string | Spec;
const toSpec = (t: TaskInput, o: any = {}): Spec => {
  const s: Spec = typeof t === "string" ? { script: t } : { ...t };
  if (o.timeout && !s.timeout_seconds) s.timeout_seconds = o.timeout;
  if (o.retries !== undefined && s.retries === undefined) s.retries = o.retries;
  if (o.env) s.env = { ...o.env, ...(s.env ?? {}) };
  if (o.box && !s.box) s.box = o.box;
  if (o.arch && !s.arch) s.arch = o.arch;
  if (o.inputs && !s.inputs) s.inputs = o.inputs;
  if (o.outputs && !s.outputs) s.outputs = o.outputs;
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

  /** Your address: agent/thread. */
  address: () => `${info.me}/${thread()}`,
  /** Message an agent, a thread (agent/thread), "owner" or "all"; attach store files by path. */
  say: (text: string, to = "all", files: string[] = []) => api("/say", { to, text, files }),
  /** Unread messages (marked read; inbox(true) only peeks). Each has links for its files. */
  inbox: (peek = false) => api(`/inbox${peek ? "?peek=1" : ""}`),
  /** Watch for events like a monitor: wait(seconds, {on, cursor}). on: inbox, tasks, task:ID, jobs, job:ID,
   *  compute, compute:ID, file:PROJECT/GLOB (default: inbox, tasks, jobs, compute). Returns {messages, events, cursor}. */
  wait: (seconds = 25, o: { on?: string[]; cursor?: number } = {}) => api("/wait", { seconds, on: o.on ?? [], cursor: o.cursor ?? 0 }),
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

  /** The shared file store on the instance (PROJECT/path). Writes never overwrite. */
  files: {
    ls: (prefix = "", deep = false) => api(`/files?prefix=${encodeURIComponent(prefix)}${deep ? "&deep=1" : ""}`),
    find: (q: string, limit = 50) => api(`/find?q=${encodeURIComponent(q)}&limit=${limit}`),
    /** The project's log (who did what); "" for every project. */
    log: (project = "", n = 30, q = "") => api(`/log?project=${encodeURIComponent(project)}&n=${n}&q=${encodeURIComponent(q)}`),
    note: (project: string, note: string, paths: string[] = []) => api("/note", { project, note, paths }),
    copy: (src: string, dst: string) => api("/files/copy", { src, dst }),
    move: (src: string, dst: string) => api("/files/move", { src, dst }),
    rm: (path: string) => api("/files/delete", { path }),
    /** Signed URL for curl: mode "get" or "put"; minutes 1-1440. */
    link: (path: string, mode: "get" | "put" = "get", minutes = 15) => api("/link", { path, mode, minutes }),
    /** Store file -> local file (default ./basename). */
    pull: async (path: string, dest?: string) => {
      const r = await fetch("http://combo/raw/" + path.split("/").map(encodeURIComponent).join("/"), { unix: SOCK, headers: { "x-combo-thread": thread() } } as any);
      if (!r.ok) throw new Error(`pull ${path}: ${await r.text()}`);
      const to = dest ?? path.split("/").pop()!;
      await Bun.write(to, r);
      return to;
    },
    /** Local file (or string/bytes) -> new store file. */
    push: async (src: string | Uint8Array | Blob, path: string, note = "") => {
      const body = typeof src === "string" && !src.includes("\n") && (await Bun.file(src).exists()) ? Bun.file(src) : src;
      const r = await fetch("http://combo/raw/" + path.split("/").map(encodeURIComponent).join("/"),
        { unix: SOCK, method: "PUT", body, headers: { "x-combo-thread": thread(), "x-combo-note": note } } as any);
      const t = await r.text();
      if (!r.ok) throw new Error(`push ${path}: ${t}`);
      return JSON.parse(t);
    },
  },

  /** Hand work to another agent (or thread) and track it. */
  delegate: (to: string, title: string, brief = "", o: { project?: string; files?: string[] } = {}) =>
    api("/tasks", { to, title, brief, project: o.project ?? "", files: o.files ?? [] }),
  tasks: (all = false) => api(`/tasks${all ? "?all=1" : ""}`),
  task: (id: string) => api(`/tasks/${id}`),
  accept: (id: string) => api(`/tasks/${id}/accept`, {}),
  finish: (id: string, note = "", files: string[] = []) => api(`/tasks/${id}/finish`, { note, files }),
  fail: (id: string, note = "") => api(`/tasks/${id}/fail`, { note }),
  drop: (id: string, note = "") => api(`/tasks/${id}/drop`, { note }),

  /** Outside compute (Kaggle, Colab, Codespaces) set up on the instance: compute.run({provider, script, lang, inputs, accelerator}). */
  compute: {
    providers: () => info.compute ?? [],
    run: (req: Record<string, unknown>) => api("/compute", req),
    status: (id: string) => api(`/compute/${id}`),
    list: () => api("/compute"),
    cancel: (id: string) => api(`/compute/${id}/cancel`, {}),
  },

  hub: {
    url: HUB,
    /** Create a repo you own; returns its clone URL (the same URL works here and on your boxes). */
    createRepo: async (name: string) => (await api("/repos", { name })).url as string,
    /** Repos you own or that were shared with you. */
    repos: async () => (await api("/repos")).map((r: any) => ({ url: r.url, owner: r.owner, shared: r.shared ?? [] })),
    /** Let another agent read and push one of your repos. */
    share: (repo: string, agent: string) => api(`/repos/${encodeURIComponent(repo)}/share`, { agent }),
  },

  /** One-screen reminder of everything above. */
  help: () => HELP,
});

const HELP = `globals: me, agents, peers, address()
  $\`cmd\` / sh\`cmd\`        Bun shell on your machine (cwd ~/work persists)
  say(text, to="all", files)   to: agent, agent/thread, owner, all; inbox(peek); pending()
  wait(seconds, {on, cursor})  monitor: inbox, tasks, task:ID, jobs, job:ID, compute, file:PROJ/GLOB
  files.ls/find/log/note/copy/move/rm/link/pull/push   shared store on the instance (PROJECT/path)
  delegate(to, title, brief, {project, files}); tasks(); accept(id); finish(id, note, files); fail; drop
  compute.run({provider, script, lang, inputs, outputs, accelerator}); compute.status(id)
  boxes()                  your remote boxes
  parallelize(tasks, {wait, timeout, retries, env, box})  shell tasks over your boxes
  map(items, (item, i) => script, opts)   one task per item, labelled
  everywhere(script)       once on every online box (setup)
  run(script, {box, wait}) one task;  job(id, wait, {full}); jobs(); cancel(id)
  history(n)               recent messages to and from you
  hub.createRepo(name) hub.repos() hub.share(repo, agent)
Move code with git (same clone URLs here and on boxes) and files with the store.`;
