// Command ci-plane-node stands in the runner image where the GitHub runner
// looks for the Node that runs the actions of a job, in front of the real one
// (node.real, next to it). On a worker with a job cache it tells the action to
// ask that instead of GitHub (internal/cache): the runner sets the address
// itself for every action, so no variable of the job could do it.
//
// Without a cache, on a pool or while it does not run, nothing changes.
//
// It is a program and not a shell script because a shell drops variables whose
// names it cannot use, and the inputs of actions have such names
// (INPUT_FAIL-ON-CACHE-MISS). It also runs in job containers without a shell.
package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

const (
	variable = "ACTIONS_RESULTS_URL="
	gitHub   = "https://results-receiver.actions.githubusercontent.com"
)

// The work directory of the runner, and where it is in a job container.
var addressFiles = []string{"/home/runner/_work/.ci-plane-cache", "/__w/.ci-plane-cache"}

func main() {
	self, err := os.Executable()
	if err == nil {
		real := self + ".real"
		err = syscall.Exec(real, append([]string{real}, os.Args[1:]...), environ(os.Environ(), addressFiles))
	}
	fmt.Fprintln(os.Stderr, "CI-Plane could not start the Node of the runner:", err)
	os.Exit(127)
}

// environ returns env with the address of the job cache in place of GitHub's,
// if there is one. Everything else stays as it is.
func environ(env, files []string) []string {
	for i, kv := range env {
		if strings.TrimSuffix(kv, "/") != variable+gitHub {
			continue
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if addr := strings.TrimSpace(string(b)); err == nil && strings.HasPrefix(addr, "http://") {
				env[i] = variable + addr
				break
			}
		}
	}
	return env
}
