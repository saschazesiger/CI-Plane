package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEnviron(t *testing.T) {
	dir := t.TempDir()
	file, empty := filepath.Join(dir, "a"), filepath.Join(dir, "empty")
	_ = os.WriteFile(file, []byte("http://172.20.0.3:8380/\n"), 0o644)
	_ = os.WriteFile(empty, nil, 0o644)
	here, github := "ACTIONS_RESULTS_URL=http://172.20.0.3:8380/", variable+gitHub+"/"
	for name, c := range map[string]struct {
		in    string
		files []string
		want  string
	}{
		"on a worker":        {github, []string{dir + "/none", file}, here},
		"without the slash":  {variable + gitHub, []string{file}, here},
		"on a pool":          {github, []string{dir + "/none"}, github},
		"an empty file":      {github, []string{empty}, github},
		"another GitHub":     {"ACTIONS_RESULTS_URL=https://ghe.example/", []string{file}, "ACTIONS_RESULTS_URL=https://ghe.example/"},
		"another host ahead": {variable + gitHub + ".evil.example/", []string{file}, variable + gitHub + ".evil.example/"},
	} {
		env := environ([]string{"A=1", c.in, "INPUT_FAIL-ON-CACHE-MISS=false"}, c.files)
		if !slices.Equal(env, []string{"A=1", c.want, "INPUT_FAIL-ON-CACHE-MISS=false"}) {
			t.Errorf("%s: %q", name, env)
		}
	}
}

// The real program gets the arguments, the input, the exit code and every
// variable, also those a shell would drop.
func TestPassesEverythingOn(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "node")
	if out, err := exec.Command("go", "build", "-o", node, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	src := filepath.Join(dir, "real.go")
	_ = os.WriteFile(src, []byte(`package main
import ("fmt";"io";"os")
func main() { b, _ := io.ReadAll(os.Stdin); fmt.Printf("%q %q %q", os.Args[1:], os.Getenv("INPUT_INCLUDE-HIDDEN-FILES"), b); os.Exit(3) }`), 0o644)
	if out, err := exec.Command("go", "build", "-o", node+".real", src).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	link := filepath.Join(dir, "link")
	_ = os.Symlink(node, link)
	for _, bin := range []string{node, link} {
		cmd := exec.Command(bin, "a b", "--c")
		cmd.Env = append(os.Environ(), "INPUT_INCLUDE-HIDDEN-FILES=false")
		cmd.Stdin = strings.NewReader("in")
		out, _ := cmd.Output()
		if string(out) != `["a b" "--c"] "false" "in"` || cmd.ProcessState.ExitCode() != 3 {
			t.Fatalf("%s: %s, exit code %d", bin, out, cmd.ProcessState.ExitCode())
		}
	}
}
