package node

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/saschazesiger/CI-Plane/internal/model"
)

// A job gets the CPUs the fewest other jobs have.
func TestPickCPUs(t *testing.T) {
	for _, c := range []struct{ want, jobs, out string }{
		{"4", "", "0,1,2,3"},
		{"4", "0-3\n", "4,5,6,7"},
		{"4", "0,1,2,3\n\n4-7\n", "0,1,2,3"},
		{"2", "0-3\n2-5\n", "6,7"},
		{"4", "0-3\n2-5\n", "6,7,0,1"},
		{"8", "0-3\n", ""},
		{"16", "", ""},
	} {
		cmd := exec.Command("awk", "-v", "want="+c.want, pickCPUs)
		cmd.Stdin = strings.NewReader("online 0-7\n" + c.jobs)
		out, err := cmd.CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != c.out {
			t.Errorf("%s CPUs beside %q: %q %v, want %q", c.want, c.jobs, got, err, c.out)
		}
	}
}

func TestCPUsOfAJob(t *testing.T) {
	s := model.DefaultSettings()
	if a, b := s.CPUsOf(2), s.CPUsOf(7.5); a != 4 || b != 8 {
		t.Errorf("%d and %d CPUs", a, b)
	}
	if s.JobCPUs = 0; s.CPUsOf(8) != 0 {
		t.Error("0 is not all")
	}
}
