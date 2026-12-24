package server

import (
	"os/exec"
	"testing"
)

func TestReason(t *testing.T) {
	for script, want := range map[string]error{
		"echo 'runq-away: someone is using it' >&2; exit 75": Busy("someone is using it"),
		"echo 'runq-away: 3 jobs run there' >&2; exit 77":    Full("3 jobs run there"),
		"echo 'runq-away: no image' >&2; exit 76":            Broken("no image"),
		"echo 'runq-away: too long' >&2; exit 124":           ErrLimit,
		"exit 255":   Busy("it does not answer"),
		"kill -9 $$": Busy("the connection was lost"),
		// Without a reason it may be a full disk, which never passes.
		"exit 2": Broken("its script ended without a reason"), "exit 75": Broken("its script ended without a reason"),
	} {
		var errs Capped
		cmd := exec.Command("bash", "-c", script)
		cmd.Stderr = &errs
		if got := reason(cmd.Run(), errs.String()); got != want {
			t.Errorf("%s: %T %v", script, got, got)
		}
	}
}
