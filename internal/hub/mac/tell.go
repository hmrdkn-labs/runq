package mac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hmrdkn-labs/runq/internal/hub"
)

// grace leaves the result to an agent that waits for it itself.
const grace = 20 * time.Second

// thread is what `t3 thread show --json` says.
type thread struct {
	Thread struct {
		Pending  int  `json:"pendingRequestCount"`
		Archived bool `json:"archived"`
	} `json:"thread"`
}

// Tell sends one line to the T3 thread of each job that has ended and whose result nobody fetched.
// A service on the Mac, which is not in this repo, calls it again and again, so it outlives agents
// and restarts. t3 is the path of T3's command.
func Tell(ctx context.Context, t3 string) error {
	open := unread()
	if len(open) == 0 {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(folder(), "tell.lock"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil // a preview of the page does it
	}
	s, err := Jobs(ctx)
	if err != nil {
		return err
	}
	var failed error
	for id, from := range open {
		if slices.ContainsFunc(slices.Concat(s.Running, s.Waiting), func(j hub.Job) bool { return j.ID == id }) {
			continue
		}
		i := slices.IndexFunc(s.Recent, func(j hub.Job) bool { return j.ID == id })
		var j hub.Job
		if i >= 0 {
			j = s.Recent[i]
		} else if j, _, err = fetch(ctx, "log", id); errors.As(err, new(Gone)) {
			told(id) // its result is gone too
			continue
		} else if err != nil {
			failed = err
			continue
		}
		if j.Ended == 0 || time.Since(time.Unix(j.Ended, 0)) < grace {
			continue
		}
		if err = Say(ctx, t3, from.Thread, line(j, from)); err == errLater {
			continue
		} else if err != nil {
			failed = err
			continue
		}
		told(id)
	}
	return failed
}

// unread lists the jobs that a thread sent and has heard nothing about.
func unread() map[string]sent {
	files, _ := filepath.Glob(filepath.Join(folder(), "*.json"))
	open := map[string]sent{}
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".json")
		if s, err := recall(id); err == nil && hub.Valid(id) && s.Thread != "" && !s.Told {
			open[id] = s
		}
	}
	return open
}

func told(id string) {
	if s, err := recall(id); err == nil && !s.Told {
		s.Told = true
		remember(id, s)
	}
}

func line(j hub.Job, from sent) string {
	result := fmt.Sprintf("ended with %d (%s)", j.Exit, j.Outcome)
	if j.Outcome == "finished" {
		result = "passed"
	}
	more := ""
	if len(from.Bring) > 0 {
		more = " and its files"
	}
	return fmt.Sprintf("[runq, not a person] Your job %s (%s in %s) %s on %s after %s. Its output%s: runq wait %s, from %s", j.ID, j.Command, j.Repo, result, j.Server, (time.Duration(j.Ended-max(j.Started, j.Queued)) * time.Second).String(), more, j.ID, from.Root)
}

// errLater: the thread has an open question, and T3 would take the line for its answer.
var errLater = errors.New("the thread waits for an answer")

// Say sends a line to a T3 thread.
func Say(ctx context.Context, t3, to, text string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, t3, "thread", "show", to, "--messages", "1", "--json").Output()
	var t thread
	if err != nil || json.Unmarshal(out, &t) != nil {
		return fmt.Errorf("thread %s cannot be read", to)
	}
	switch {
	case t.Thread.Archived:
		return nil
	case t.Thread.Pending > 0:
		return errLater
	}
	if err = exec.CommandContext(ctx, t3, "thread", "send", to, text).Run(); err != nil {
		return fmt.Errorf("thread %s cannot be told", to)
	}
	return nil
}
