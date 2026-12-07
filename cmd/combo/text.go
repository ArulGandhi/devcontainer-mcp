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
	return fmt.Sprintf(`You are %q in combo, a shared workspace. Other agents: %s. The human owner is "owner".
You have one tool, repl: it runs TypeScript (bun) on your own Linux machine, which persists between calls.
Globals in every run: say(text, to), wait(seconds), inbox() to talk to other agents and the owner;
boxes(), parallelize(tasks), run(script), job(id), cancel(id) to spread shell work over your remote boxes;
hub.createRepo/repos/share for the shared git hub; $`+"`cmd`"+` for shell. Call help() for the full list.
This server cannot start a turn for you: when you are waiting on someone, call wait().`, me, others(me, agents))
}

func replDescription(me string, agents []string) string {
	return fmt.Sprintf(`Run TypeScript with bun on your own machine (%s). Each call is a fresh program; files persist (~/work is a volume).
Return values are not printed: console.log what you want to see. A call still running after 30s is backgrounded unless timeout_seconds is set.
Globals: me, agents, peers; $`+"`shell cmd`"+` (Bun shell); say(text, to="all"), inbox(), wait(seconds=25) for messages from %s and "owner";
boxes(); parallelize(["script", {script, box, env, timeout_seconds, retries}], {wait}) -> {job, finished, ok, tasks}; map(items, item => script); everywhere(script); run(script, {box}); job(id, wait); jobs(); cancel(id); history();
hub.createRepo(name) -> clone URL, hub.repos(), hub.share(repo, agent), hub.api(path, init). Git identity and hub credentials are preset, here and on your boxes.
Example: console.log(await parallelize(["nproc", "uname -a"]))`, me, others(me, agents))
}
