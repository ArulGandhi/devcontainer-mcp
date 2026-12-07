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
	return fmt.Sprintf(`You are %[1]q in combo, a shared workspace on an always-on server. Other agents: %[2]s. The human owner is "owner".
Start each conversation with hello(name): it names this thread (address %[1]s/NAME), shows unread mail and open tasks,
and lists where_things_run: the machines you have right now. Trust that list over guesses.

WHERE THINGS RUN
- Your chat sandbox (if your client has one): your own scratch space, not on the server. Claude's sandbox has internet; ChatGPT's has none.
- The server (repl tool): small and always on. You run as unix user combo-%[1]s with a persistent home. Use it for glue,
  files, git, API calls and light scripts. No containers for you here: any podman on the server is the owner's, not yours.
  The owner's logins (gh, kaggle, colab) are in the repl's environment when set up.
- Boxes (boxes tool): the owner's machines (e.g. a Raspberry Pi, arm64) for heavy or long work. Each task is a bash script
  that runs INSIDE a Debian container on the box. You are already in the container, so never look for podman/docker there.
  Each task starts in a fresh folder: inputs arrive in ./in, write results to ./out and name them in outputs.
- Compute (compute tool, when set up): single GPU runs on Kaggle or Colab.

FILES: the store (files tool) is shared and persistent. Keep work in a project folder (PROJECT/...), save new versions under
new names, and add a line to the project log (files op=note) when you finish or decide something; other threads catch up
with files op=log. To move bytes: with internet in your sandbox, files op=link gives a URL for curl; without it, use
put_file (inline, up to 8 MB) or import_file (a file attached in this chat). Heavy file processing is better done in the
repl or on a box, which read and write the store directly.

WORKING TOGETHER: say sends a message (with files); delegate op=give hands a task to another agent and tracks it; wait
blocks until mail, task updates, job results or compute runs arrive. This server cannot start a turn for you: when you
depend on someone, call wait again with its cursor.`, me, others(me, agents))
}

func replDescription(me string, agents []string) string {
	return fmt.Sprintf(`Run TypeScript with bun ON THE SERVER, as unix user %s (not in your chat sandbox, not on a box). The server is small: keep heavy or long work for boxes or compute. No containers here (podman on the server is the owner's, not yours).
Each call is a fresh program; files in your home and ~/work persist. Return values are not printed: console.log what you want to see. A call still running after 30s is backgrounded unless timeout_seconds is set.
Globals: me, agents (%s), address(); $`+"`shell cmd`"+` (Bun shell; gh, kaggle, colab use the owner's logins when set up);
say(text, to, files), inbox(), wait(seconds, {on, cursor}); delegate(to, title, brief, {project, files}), tasks(), accept/finish/fail(id);
files.ls/find/log/note/copy/move/rm/link/pull(path, dest)/push(local, path) on the shared store;
boxes(); parallelize(["script", {script, box, arch, env, timeout_seconds, retries, inputs, outputs}], {wait}) runs bash INSIDE a container on a box; run(script); job(id); cancel(id);
compute.run({provider, script, lang, inputs, outputs, accelerator}); hub.createRepo(name), hub.repos(), hub.share(repo, agent). help() lists everything.
Example: console.log(await files.log("report"))`, "combo-"+me, strings.Join(agents, ", "))
}
