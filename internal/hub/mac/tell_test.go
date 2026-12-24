package mac

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hmrdkn-labs/runq/internal/hub"
)

// A thread hears once of a job that ended and that it did not fetch, and never as the answer to an
// open question.
func TestTell(t *testing.T) {
	long := time.Now().Add(-time.Minute).Unix()
	ended := hub.Job{ID: id, Order: hub.Order{Repo: "shop", Command: "job.sh"}, Server: "homelab", Queued: long - 90, Started: long - 60, Ended: long, Outcome: "failed", Exit: 7}
	passed, fresh, runs := ended, ended, ended
	passed.Outcome, passed.Exit = "finished", 0
	fresh.Ended = time.Now().Unix()
	runs.Ended, runs.Outcome = 0, ""
	for name, c := range map[string]struct {
		state  hub.State
		from   sent
		show   string
		sends  string // exit code of "t3 thread send"
		want   string
		isTold bool
	}{
		"failed":          {hub.State{Recent: []hub.Job{ended}}, sent{Thread: "me"}, `{"thread":{}}`, "0", "ended with 7 (failed) on homelab after 1m0s", true},
		"passed":          {hub.State{Recent: []hub.Job{passed}}, sent{Thread: "me", Bring: []string{"out"}}, `{"thread":{}}`, "0", "passed on homelab after 1m0s. Its output and its files: runq wait " + id, true},
		"question open":   {hub.State{Recent: []hub.Job{ended}}, sent{Thread: "me"}, `{"thread":{"pendingRequestCount":1}}`, "0", "", false},
		"archived":        {hub.State{Recent: []hub.Job{ended}}, sent{Thread: "me"}, `{"thread":{"archived":true}}`, "0", "", true},
		"t3 down":         {hub.State{Recent: []hub.Job{ended}}, sent{Thread: "me"}, ``, "0", "", false},
		"send failed":     {hub.State{Recent: []hub.Job{ended}}, sent{Thread: "me"}, `{"thread":{}}`, "1", "ended with 7", false},
		"just ended":      {hub.State{Recent: []hub.Job{fresh}}, sent{Thread: "me"}, `{"thread":{}}`, "0", "", false},
		"still runs":      {hub.State{Running: []hub.Job{runs}}, sent{Thread: "me"}, `{"thread":{}}`, "0", "", false},
		"fetched already": {hub.State{Recent: []hub.Job{ended}}, sent{Thread: "me", Told: true}, `{"thread":{}}`, "0", "", true},
		"from no thread":  {hub.State{Recent: []hub.Job{ended}}, sent{}, `{"thread":{}}`, "0", "", false},
		"result gone too": {hub.State{}, sent{Thread: "me"}, `{"thread":{}}`, "0", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("PATH", home+":"+os.Getenv("PATH"))
			b, _ := json.Marshal(c.state)
			os.WriteFile(filepath.Join(home, "state"), b, 0600)
			os.WriteFile(filepath.Join(home, "show"), []byte(c.show), 0600)
			os.WriteFile(filepath.Join(home, "ssh"), []byte("#!/bin/sh\ncase \"$*\" in *' jobs') cat \"$HOME/state\";; *) echo 'runq-hub: there is no job' >&2; exit 1;; esac\n"), 0755)
			t3 := filepath.Join(home, "t3")
			os.WriteFile(t3, []byte("#!/bin/sh\n[ \"$2\" = show ] && { cat \"$HOME/show\"; exit; }\necho \"$3|$4\" >>\"$HOME/said\"; exit "+c.sends+"\n"), 0755)
			if err := remember(id, c.from); err != nil {
				t.Fatal(err)
			}
			Tell(context.Background(), t3)
			said, _ := os.ReadFile(filepath.Join(home, "said"))
			if c.want == "" && len(said) > 0 || !strings.Contains(string(said), c.want) || c.want != "" && !strings.HasPrefix(string(said), "me|") {
				t.Errorf("said %q", said)
			}
			if s, err := recall(id); err != nil || s.Told != c.isTold {
				t.Errorf("told %t %v", s.Told, err)
			}
			if c.isTold {
				Tell(context.Background(), t3)
				if again, _ := os.ReadFile(filepath.Join(home, "said")); len(again) != len(said) {
					t.Error("told twice")
				}
			}
		})
	}
}
