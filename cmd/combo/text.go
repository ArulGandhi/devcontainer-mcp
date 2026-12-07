package main

import (
	"fmt"
	"strings"
)

func others(me string, agents []string) string {
	var o []string
	for _, a := range agents {
		if a != me {
			o = append(o, a)
		}
	}
	if len(o) == 0 {
		return "none"
	}
	return strings.Join(o, ", ")
}

func instructions(me string, agents []string) string {
	return fmt.Sprintf(`You are %q in combo, a shared workspace on an always-on server. Other agents: %s. The human owner is "owner".
Start each conversation with hello(name): it names this thread (address %s/NAME) so other threads and agents can reach it, and shows unread mail and open tasks.

Files: the store (files tool) is shared and persistent. Keep each piece of work in a project folder (PROJECT/...), save new versions under new names,
and write a line to the project log (files op=note) when you finish or decide something: other threads catch up with files op=log.
Moving bytes: if your sandbox has network, files op=link mode=put gives a URL to upload with curl (mode=get to download), so bytes never pass through
this chat. Otherwise use put_file (inline, up to 8 MB) or import_file (a file attached in this chat).

Working together: say sends a message (with files); delegate op=give hands a task to another agent and tracks it; wait blocks until mail, task
updates, job results or compute runs arrive. This server cannot start a turn for you, so when you depend on someone, call wait again with its cursor.

Compute: repl runs TypeScript (bun) on your own small workspace on the server: good for glue, not heavy work. Heavy work goes to boxes (your
machines with podman: boxes op=run with bash tasks, inputs and outputs) or to compute (Kaggle, Colab, Codespaces if set up).`, me, others(me, agents), me)
}

func replDescription(me string, agents []string) string {
	return fmt.Sprintf(`Run TypeScript with bun in your workspace on the server (user %s; small: keep heavy work for boxes or compute). Each call is a fresh program; files in ~ persist.
Return values are not printed: console.log what you want to see. A call still running after 30s is backgrounded unless timeout_seconds is set.
Globals: me, agents (%s), address(); $`+"`shell cmd`"+` (Bun shell);
say(text, to, files), inbox(), wait(seconds, {on, cursor}) for messages and events; delegate(to, title, brief, {project, files}), tasks(), accept/finish/fail(id);
files.ls/find/log/note/copy/move/rm/link/pull(path, dest)/push(local, path) on the shared store;
boxes(); parallelize(["script", {script, box, arch, env, timeout_seconds, retries, inputs, outputs}], {wait}); map(items, item => script); everywhere(script); run(script); job(id); cancel(id);
compute.run({provider, script, lang, inputs, outputs, accelerator}); hub.createRepo(name) -> clone URL, hub.repos(), hub.share(repo, agent). help() lists everything.
Example: console.log(await files.log("report"))`, "combo-"+me, strings.Join(agents, ", "))
}
