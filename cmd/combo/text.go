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

func shellDescription(me string) string {
	return fmt.Sprintf(`Your shell: bash ON THE SERVER as unix user %s, in ~/work (persists). This is your home base: files, git, gh, scripts, API calls.
The server is small (no containers for you here; any podman you see is the owner's). For heavy or long work, use the box command from this shell
to run it on a box (the owner's machines, e.g. raspberrypi arm64), each run inside a container there:
  box ls                                                   your boxes
  box run -- 'uname -m; nproc'                             run there, wait, print output, exit with its code
  box run -f train.py -f data.csv -o 'out/**' -- python3 train.py   copy local files along, bring results back here
  box run -t 3600 -d -- 'long job'; box job ID; box cancel ID
Inside a box: bash, git, gh, curl, jq, python3+pip/venv, bun, make, g++; sudo apt-get update && sudo apt-get install -y PKG works; no podman there either (you're already in the container).
The owner's logins are in the environment when set up (gh, kaggle, colab --auth adc). Output is capped; a call still running after 30s is
backgrounded unless timeout_seconds is set.`, "combo-"+me)
}

func instructions(me string, agents []string) string {
	return fmt.Sprintf(`You are %[1]q in combo, a shared workspace on an always-on server. Other agents: %[2]s. The human owner is "owner".
Start each conversation with hello(name): it names this thread (address %[1]s/NAME), shows unread mail and open tasks,
and lists where_things_run: the machines you have right now. Trust that list over guesses.

WHERE THINGS RUN
- The server: your home base. The shell tool gives you bash there as unix user combo-%[1]s (home and ~/work persist;
  other agents can't read them). Use it for files, git, gh, scripts and API calls. It is small, and you get no containers
  there: any podman on the server is the owner's, not yours. The owner's logins (gh, kaggle, colab) are in its environment when set up.
- Boxes: the owner's bigger machines (e.g. raspberrypi, arm64), one hop from your shell. Run work there with the box command:
  box ls; box run -- 'cmd'; box run -f in.csv -o 'out/**' -- python3 job.py (copies files along and brings results back).
  Each run executes inside a Debian container on the box: you are already in the container, so don't look for podman/docker there.
  The boxes tool does the same from outside the shell.
- Compute (compute tool, when set up): single GPU runs on Kaggle or Colab.
- Your chat sandbox, if your client has one, is separate from all of this. Claude's sandbox has internet; ChatGPT's has none.

FILES: the store (files tool) is shared and persistent. Keep work in a project folder (PROJECT/...), save new versions under
new names, and add a line to the project log (files op=note) when you finish or decide something; other threads catch up
with files op=log. To move bytes from a chat sandbox: with internet, files op=link gives a URL for curl; without it, use
put_file (inline, up to 8 MB) or import_file (a file attached in this chat). Do file processing in your shell or on a box.
Make documents (PDF, docx, pptx, xlsx, charts) in your shell, not in a chat sandbox, then LOOK at them with view (pages come
back as images) and fix what looks wrong before handing them over.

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
