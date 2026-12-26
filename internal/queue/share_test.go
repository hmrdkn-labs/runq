package queue

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestJudge(t *testing.T) {
	ran := func(key, outcome string, change ...func(*Job)) Job {
		j := Job{Key: key, Started: 1, Outcome: outcome, PeakMB: 900, Cores: 0.7}
		for _, f := range change {
			f(&j)
		}
		return j
	}
	chrome := func(j *Job) { j.Starts = "Google Chrome" }
	old := func(big string) func(*Job) { return func(j *Job) { j.Big = big } }
	history := []Job{
		ran("once", "finished"), ran("failed", "failed"), ran("failed", "failed"), ran("failed", "failed"),
		ran("three", "finished", chrome), ran("three", "failed", old("it starts Google Chrome")), ran("three", "finished", chrome),
		ran("grew", "finished", func(j *Job) { j.PeakMB = 8000 }), ran("grew", "finished"),
		ran("grew before", "finished", old("it starts Google Chrome"), func(j *Job) { j.Cores = 4.4 }),
		ran("swift", "finished", old("it starts swift-package")), ran("cargo", "finished", func(j *Job) { j.Starts = "cargo" }),
	}
	for range 5 {
		history = append(history, ran("long ago", "finished"))
	}
	history = slices.Insert(history, 0, ran("long ago", "finished", old("4.4 cores")))
	for name, want := range map[string]struct {
		alone, closed bool
		runs          int
	}{
		"new": {}, "once": {runs: 1}, "failed": {}, "three": {runs: 3}, "long ago": {runs: 5},
		"grew": {true, true, 0}, "grew before": {true, true, 0}, "swift": {alone: true, runs: 1}, "cargo": {alone: true, runs: 1},
	} {
		got := judge(Job{Key: name, Class: "browser"}, []string{"bun", "x.ts"}, history)
		if (got.alone != "") != want.alone || got.closed != want.closed || got.runs != want.runs {
			t.Errorf("%s: %+v", name, got)
		}
	}
	for command, want := range map[string]verdict{
		"bun --bun /r/checks/lib/../ts/ui.mjs --accept": {alone: "it compares pictures", closed: true},
		"nice swift build": {alone: "it names swift"}, "bun x.browser.ts": {},
	} {
		if got := judge(Job{Key: "new"}, strings.Fields(command), history); got != want {
			t.Errorf("%s: %+v", command, got)
		}
	}
}

// fresh ends with the code in its folder's file "ok".
const fresh = "touch started; while [ ! -e ok ]; do sleep 0.05; done; exit $(cat ok)"

func (r rig) finish(dir, code string) {
	os.WriteFile(filepath.Join(dir, "ok.new"), []byte(code), 0644)
	os.Rename(filepath.Join(dir, "ok.new"), filepath.Join(dir, "ok"))
}

// A new command is joined once it has stayed small, a build too, though it starts alone. heavy.sh's
// jobs still wait for all of them.
func TestSettles(t *testing.T) {
	for name, first := range map[string]string{"new": fresh, "build": fresh + " # swift build"} {
		r := newRig(t)
		t.Setenv("RUNQ_TEST_SETTLE", "1500ms")
		dirs := r.checkouts(3)
		one := r.runqIn(dirs[0], "browser", first)
		r.until("first", r.state(1, 0))
		two := r.runqIn(dirs[1], "browser", fresh+" # two")
		time.Sleep(700 * time.Millisecond)
		if !r.state(1, 1)() {
			t.Fatal(name, "joined before it was measured")
		}
		r.until("both", r.state(2, 0))
		three := r.runqIn(dirs[2], "build", fresh+" # cargo")
		heavy := r.heavy("touch big")
		time.Sleep(2 * time.Second)
		if !r.state(2, 2)() || r.exists("big")() {
			t.Fatal(name, "a build or heavy.sh did not wait")
		}
		for _, d := range dirs {
			r.finish(d, "0")
		}
		for _, c := range []*exec.Cmd{one, two, three, heavy} {
			if code := r.code(c); code != 0 {
				t.Fatal(name, code)
			}
		}
		h := r.q.history()
		if !strings.HasPrefix(h[0].Beside, "repo browser ") || !strings.HasPrefix(h[1].Beside, "repo browser ") || h[2].Beside != "" {
			t.Fatalf("%s: %+v", name, h)
		}
	}
}

// Once it takes too much, nobody joins a job any more, although others did before.
func TestGrows(t *testing.T) {
	r := newRig(t)
	t.Setenv("RUNQ_TEST_SETTLE", "200ms")
	dirs := r.checkouts(3)
	r.runqIn(dirs[0], "test", "touch started; while [ ! -e grow ]; do sleep 0.05; done; for i in 1 2 3 4; do (while :; do :; done) & done; while [ ! -e ok ]; do sleep 0.05; done; kill $(jobs -p)")
	r.until("first", r.state(1, 0))
	r.runqIn(dirs[1], "test", fresh)
	r.until("both", r.state(2, 0))
	os.WriteFile(filepath.Join(dirs[0], "grow"), nil, 0644)
	r.until("it is large", func() bool {
		s, _ := (&Reader{Queue: r.q}).Read()
		return slices.ContainsFunc(s.Running, func(j Job) bool { return j.Big != "" && !j.Shares })
	})
	r.runqIn(dirs[2], "test", fresh)
	r.until("the third waits", func() bool {
		s, _ := (&Reader{Queue: r.q}).Read()
		return len(s.Waiting) == 1 && s.Waiting[0].Reason == "a job that runs now is larger than expected"
	})
	r.finish(dirs[0], "0")
}

// A failure beside another job counts only when the command also fails alone. But a failure that nobody
// can explain stands, and what may change something is never started again.
func TestFailsBeside(t *testing.T) {
	const once, twice = "echo x >>n; exit 5", "echo x >>n; echo run $(wc -l <n); [ $(wc -l <n) -gt 1 ]"
	for name, c := range map[string]struct {
		class, script string
		log           bool // its output goes to a file, as in the checks repo
		during        string
		code, runs    int
		message       string
	}{
		"passes alone":       {"test", twice, true, "", 0, 2, "runq: passed at the second try: sh, alone. It had failed beside repo test"},
		"fails again":        {"browser", once, true, "", 5, 2, "runq: it failed (5) beside repo test. Running it once more, alone"},
		"a random test":      {"test", "echo x >>n; echo counterexample; [ $(wc -l <n) -gt 1 ]", true, "", 1, 1, "runq: a random test found a case that breaks it: a case"},
		"output not read":    {"test", "echo x >>n; echo counterexample; [ $(wc -l <n) -gt 1 ]", false, "", 1, 2, "so its failure (1) stands"},
		"a build":            {"build", twice, true, "", 1, 1, "It was not started again, because it may have changed something"},
		"an install":         {"install", twice, true, "", 1, 1, "It was not started again"},
		"sharing went off":   {"test", twice, true, "off", 0, 2, "runq: passed at the second try: "},
		"stopped by a limit": {"test", "echo x >>n; [ $(wc -l <n) -gt 1 ] || sleep 60", true, "", 0, 2, "runq: it failed (124) beside repo test."},
		"interrupted":        {"test", once, true, "interrupt", 130, 1, "Running it once more, alone"},
	} {
		r := newRig(t)
		t.Setenv("RUNQ_TEST_SETTLE", "200ms")
		dirs := r.checkouts(2)
		neighbour := r.runqIn(dirs[0], "test", fresh)
		r.until("neighbour", func() bool { s, _ := (&Reader{Queue: r.q}).Read(); return len(s.Running) == 1 && s.Running[0].Shares })
		if strings.HasPrefix(name, "stopped") {
			t.Setenv("RUNQ_TEST_LIMIT", "2s")
		}
		argv := []string{"/bin/sh", "-c", "touch began; sleep 1.1; " + c.script}
		if c.log {
			argv = append([]string{"/bin/sh", "-c", `exec >"$1" 2>&1; shift; exec "$@"`, "_", filepath.Join(dirs[1], "log")}, argv...)
		}
		cmd := exec.Command(os.Args[0], argv...)
		cmd.Env, cmd.Dir = append(os.Environ(), "RUNQ_TEST="+c.class), dirs[1]
		cmd.Stdout = new(strings.Builder) // through a pipe
		errs, _ := os.OpenFile(r.path("err"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		cmd.Stderr = errs
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if c.during == "off" {
			r.until("began", func() bool { _, err := os.Stat(filepath.Join(dirs[1], "began")); return err == nil })
			r.q.Share("why")
		}
		if c.runs == 2 || c.during == "interrupt" {
			r.until(name+": waits for its turn alone", func() bool {
				s, _ := (&Reader{Queue: r.q}).Read()
				return len(s.Running) == 1 && len(s.Waiting) == 1 && s.Waiting[0].Again
			})
			time.Sleep(200 * time.Millisecond)
			if b, _ := os.ReadFile(filepath.Join(dirs[1], "n")); strings.Count(string(b), "x") != 1 {
				t.Fatal(name, "ran again beside its neighbour")
			}
			if c.during == "interrupt" {
				cmd.Process.Signal(os.Interrupt)
			} else {
				r.finish(dirs[0], "0")
				r.code(neighbour)
			}
		}
		code := r.code(cmd)
		r.finish(dirs[0], "0")
		r.code(neighbour)
		b, _ := os.ReadFile(filepath.Join(dirs[1], "n"))
		said, _ := os.ReadFile(r.path("err"))
		if code != c.code || strings.Count(string(b), "x") != c.runs || !strings.Contains(string(said), c.message) || !r.lockFree() {
			t.Errorf("%s: %d after %d runs\n%s", name, code, strings.Count(string(b), "x"), said)
		}
		if (code != 0) == strings.Contains(string(said), "passed at the second try") {
			t.Errorf("%s: exit %d, and it said\n%s", name, code, said)
		}
		top, _ := filepath.EvalSymlinks(dirs[1])
		mine := slices.DeleteFunc(r.q.history(), func(j Job) bool { return j.Checkout != hash(top) || j.Started == 0 })
		if len(mine) != c.runs || mine[0].Beside == "" || mine[0].Again || c.runs == 2 && (!mine[1].Again || mine[1].Beside != "" || mine[1].Key != mine[0].Key) {
			t.Errorf("%s: %+v", name, mine)
		}
		if name == "passes alone" {
			kept, _ := filepath.Glob(filepath.Join(r.q.dir(), "failed-beside", "*.log"))
			if len(kept) != 1 {
				t.Fatal(kept)
			}
			if b, _ := os.ReadFile(kept[0]); strings.Join(strings.Fields(string(b)), " ") != "run 1" {
				t.Errorf("kept %q", b)
			}
		}
	}

	r := newRig(t) // without a neighbour a failure is a failure
	if code := r.code(r.runq("test", once)); code != 5 {
		t.Fatal(code)
	}
	if b, _ := os.ReadFile(r.path("n")); string(b) != "x\n" {
		t.Fatalf("%q", b)
	}
}

// One command in two checkouts may use one fixed port. And while a job starts, nobody looks who runs.
func TestApart(t *testing.T) {
	r := newRig(t)
	t.Setenv("RUNQ_TEST_SETTLE", "200ms")
	dirs := r.checkouts(3)
	reason := func(want string) func() bool {
		return func() bool {
			s, _ := (&Reader{Queue: r.q}).Read()
			return len(s.Running) == 1 && len(s.Waiting) == 1 && s.Waiting[0].Reason == want
		}
	}
	one := r.runqIn(dirs[0], "browser", fresh)
	r.until("one", r.state(1, 0))
	two := r.runqIn(dirs[1], "browser", fresh)
	r.until("the same command waits", reason("the same command runs in another checkout"))
	r.finish(dirs[0], "0")
	r.code(one)
	r.until("two", r.state(1, 0))

	starting, err := os.OpenFile(filepath.Join(r.q.dir(), "start.lock"), os.O_RDWR|os.O_CREATE, 0644)
	if err != nil || syscall.Flock(int(starting.Fd()), syscall.LOCK_EX) != nil {
		t.Fatal(err)
	}
	three := r.runqIn(dirs[2], "browser", fresh+" # three")
	r.until("it waits for the one that starts", reason("another job is just starting"))
	starting.Close()
	r.until("both", r.state(2, 0))
	r.finish(dirs[1], "0")
	r.finish(dirs[2], "0")
	if a, b := r.code(two), r.code(three); a != 0 || b != 0 {
		t.Fatal(a, b)
	}
}

// What a job read from a pipe is gone, so it has no neighbours and never needs to run again.
func TestReadsInput(t *testing.T) {
	r := newRig(t)
	t.Setenv("RUNQ_TEST_SETTLE", "200ms")
	dirs := r.checkouts(2)
	r.runqIn(dirs[0], "test", fresh)
	r.until("neighbour", func() bool { s, _ := (&Reader{Queue: r.q}).Read(); return len(s.Running) == 1 && s.Running[0].Shares })
	cmd := exec.Command(os.Args[0], "/bin/sh", "-c", "read a; [ $a = word ]")
	cmd.Env, cmd.Dir, cmd.Stdin = append(os.Environ(), "RUNQ_TEST=test"), dirs[1], strings.NewReader("word\n")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r.until("it waits", r.state(1, 1))
	time.Sleep(300 * time.Millisecond)
	if !r.state(1, 1)() {
		t.Fatal("it did not wait to be alone")
	}
	r.finish(dirs[0], "0")
	if code := r.code(cmd); code != 0 {
		t.Fatal(code)
	}
}

// The switch brings the old rules back at once, also for those that wait. A Mac short of memory
// turns it by itself, but only when jobs share.
func TestSwitch(t *testing.T) {
	r := newRig(t)
	t.Setenv("RUNQ_TEST_SETTLE", "200ms")
	dirs := r.checkouts(3)
	one := r.runqIn(dirs[0], "browser", fresh)
	r.until("one", r.state(1, 0))
	os.WriteFile(r.path("room-strained"), nil, 0644)
	time.Sleep(500 * time.Millisecond)
	if r.q.Off() != "" {
		t.Fatal("off, though nothing was shared")
	}
	os.Remove(r.path("room-strained"))
	two := r.runqIn(dirs[1], "browser", fresh+" # two")
	r.until("two together", r.state(2, 0))
	os.WriteFile(r.path("room-strained"), nil, 0644)
	r.until("off", func() bool { return strings.HasSuffix(r.q.Off(), ": macOS reported that memory is short") })
	told := []string{}
	for _, err := range []error{errLost, nil, nil} { // told once, and again only after it could not be told
		r.q.TellOff(func(why string) error { told = append(told, why); return err })
	}
	if len(told) != 2 || told[1] != r.q.Off() {
		t.Fatal(told)
	}
	three := r.runqIn(dirs[2], "browser", fresh+" # three")
	r.finish(dirs[1], "0")
	r.code(two)
	time.Sleep(400 * time.Millisecond)
	if !r.state(1, 1)() {
		t.Fatal("a browser job joined another with sharing off")
	}
	os.Remove(r.path("room-strained"))
	if err := r.q.Share(""); err != nil || r.q.Off() != "" || r.q.Share("") != nil {
		t.Fatal(err)
	}
	r.until("two together again", r.state(2, 0))
	r.q.Share("by a person")
	r.q.TellOff(func(string) error { t.Error("told of what a person did"); return nil })
	r.finish(dirs[0], "0")
	r.finish(dirs[2], "0")
	r.code(one)
	r.code(three)
}
