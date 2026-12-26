package queue

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary stands in for runq: with RUNQ_TEST set it queues its arguments and exits.
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == HoldArg {
		os.Exit(Hold(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "launch" { // a script that drives the browser in its folder
		cmd := exec.Command("./Google Chrome", os.Args[2:]...)
		if cmd.Start() != nil {
			os.Exit(1)
		}
		cmd.Wait()
		os.Exit(0)
	}
	if os.Args[len(os.Args)-1] == "stray" {
		signal.Ignore(syscall.SIGTERM)
		os.WriteFile("stray", []byte(strconv.Itoa(os.Getpid())), 0644)
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	if os.Args[len(os.Args)-1] == "detach" {
		cmd := exec.Command(os.Args[0], "stray")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if cmd.Start() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if class := os.Getenv("RUNQ_TEST"); class != "" {
		limit, _ := time.ParseDuration(os.Getenv("RUNQ_TEST_LIMIT"))
		wait, _ := time.ParseDuration(os.Getenv("RUNQ_TEST_WAIT"))
		window, _ := time.ParseDuration(os.Getenv("RUNQ_TEST_WINDOW"))
		settle, _ := time.ParseDuration(os.Getenv("RUNQ_TEST_SETTLE"))
		os.Exit(Default().Run(os.Args[1:], Options{Class: class, Limit: limit, QueueLimit: wait, Poll: 20 * time.Millisecond, Grace: 300 * time.Millisecond, Log: os.Stderr,
			Window: window, Settle: settle,
			Strained: func() bool { _, err := os.Stat(os.Getenv("RUNQ_TEST_ROOM") + "-strained"); return err == nil },
			Cases: func(output []byte) []string {
				if strings.Contains(string(output), "counterexample") {
					return []string{"a case"}
				}
				return nil
			},
			Blocked: func(_ func(int) bool, beside bool) (string, error) {
				file := os.Getenv("RUNQ_TEST_ROOM")
				if beside {
					file += "-beside"
				}
				b, _ := os.ReadFile(file)
				if string(b) == "unreadable" {
					return "", errors.New("cannot read free memory")
				}
				return string(b), nil
			}}))
	}
	code := m.Run()
	// A holder outlives its runq on purpose, so a test can leave one running for good.
	table, _ := processes()
	for pid := range table {
		if pid != os.Getpid() && executable(pid) == os.Args[0] {
			fmt.Println("FAIL: a test left process", pid, "running")
			syscall.Kill(pid, syscall.SIGKILL)
			code = 1
		}
	}
	os.Exit(code)
}

type rig struct {
	*testing.T
	dir string
	q   Queue
}

func newRig(t *testing.T) rig {
	dir := t.TempDir()
	t.Setenv("CHECK_HEAVY_LOCK", filepath.Join(dir, "heavy.lock"))
	t.Setenv("CHECK_HEAVY_POLL", "0.05")
	t.Setenv(heldBy, "") // these tests may themselves run through runq
	t.Setenv("CHECK_PROBE_MEMORY", "echo 80")
	t.Setenv("CHECK_PROBE_BUSY", "true")
	t.Setenv("RUNQ_TEST_LIMIT", "1m")
	t.Setenv("RUNQ_TEST_WINDOW", "100ms")
	t.Setenv("RUNQ_TEST_SETTLE", "1h")
	t.Setenv("RUNQ_TEST_ROOM", filepath.Join(dir, "room"))
	r := rig{t, dir, Default()}
	t.Cleanup(func() { // after the commands below were killed
		for _, f := range r.q.jobFiles() {
			if j, ok := readJob(f); ok && j.Holder > 1 {
				syscall.Kill(-j.Holder, syscall.SIGKILL) // it leads its own group
			}
		}
	})
	return r
}
func (r rig) path(name string) string { return filepath.Join(r.dir, name) }
func (r rig) start(cmd *exec.Cmd) *exec.Cmd {
	r.Helper()
	cmd.Dir = r.dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		r.Fatal(err)
	}
	r.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }) // with heavy.sh's children
	return cmd
}
func (r rig) runq(class, script string) *exec.Cmd {
	r.Helper()
	cmd := exec.Command(os.Args[0], "/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "RUNQ_TEST="+class)
	errs, _ := os.OpenFile(r.path("err"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	cmd.Stderr = errs
	return r.start(cmd)
}
func (r rig) heavy(script string) *exec.Cmd {
	r.Helper()
	lib, _ := filepath.Abs("testdata/heavy.sh")
	return r.start(exec.Command("/bin/bash", "-c", `source "$1"; heavy_run /bin/sh -c "$2"`, "_", lib, script))
}
func (r rig) until(what string, ok func() bool) {
	r.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	b, _ := os.ReadFile(r.path("err"))
	r.Fatalf("never happened: %s\n%s", what, b)
}
func (r rig) exists(name string) func() bool {
	return func() bool { _, err := os.Stat(r.path(name)); return err == nil }
}
func (r rig) waiting(n int) func() bool {
	return func() bool { s, err := (&Reader{Queue: r.q}).Read(); return err == nil && len(s.Waiting) == n }
}
func (r rig) code(cmd *exec.Cmd) int { return exitCode(cmd.Wait()) }
func (r rig) lockFree() bool {
	f, err := os.OpenFile(r.q.Lock, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}
func (r rig) pid(name string) int {
	b, _ := os.ReadFile(r.path(name))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}
func gone(pid int) func() bool {
	return func() bool { table, err := processes(); _, ok := table[pid]; return err == nil && !ok }
}

// runq and heavy.sh waiters are served in the order they came, never two at once.
func TestOneOrderWithHeavySh(t *testing.T) {
	r := newRig(t)
	job := func(n string) string {
		return fmt.Sprintf("mkdir %[1]s/alone || echo overlap >>%[1]s/order; echo %[2]s >>%[1]s/order; sleep 0.1; rmdir %[1]s/alone", r.dir, n)
	}
	first := r.heavy("touch started; while [ ! -e go ]; do sleep 0.05; done")
	r.until("first job", r.exists("started"))
	all := []*exec.Cmd{first}
	for i := range 6 {
		if i%2 == 0 {
			all = append(all, r.runq("build", job(strconv.Itoa(i))))
		} else {
			all = append(all, r.heavy(job(strconv.Itoa(i))))
		}
		r.until("waiter "+strconv.Itoa(i), r.waiting(i+1))
	}
	all[3].Process.Kill() // number 2 dies outright and must not hold up the rest
	os.WriteFile(r.path("go"), nil, 0644)
	for i, cmd := range all {
		if code := r.code(cmd); code != 0 && i != 3 {
			t.Fatalf("job %d exited %d", i, code)
		}
	}
	if b, _ := os.ReadFile(r.path("order")); string(b) != "0\n1\n3\n4\n5\n" {
		t.Fatalf("order %q", b)
	}
	if !r.lockFree() || !r.waiting(0)() {
		t.Fatal("queue not empty")
	}
}

func TestExitCodes(t *testing.T) {
	r := newRig(t)
	for script, want := range map[string]int{"exit 0": 0, "exit 7": 7, "exit 75": 75, "kill -9 $$": 137} {
		if got := r.code(r.runq("test", script)); got != want {
			t.Fatalf("%q: %d", script, got)
		}
	}
	t.Setenv("RUNQ_TEST_LIMIT", "300ms")
	if got := r.code(r.runq("test", "sleep 30")); got != 124 || !r.lockFree() {
		t.Fatal("time limit", got)
	}
	jobs := r.q.history()
	if len(jobs) != 5 || jobs[4].Outcome != "timed out" || jobs[4].Command != "sh" {
		t.Fatal(jobs)
	}
}

// stubborn leaves the session, loses its parent at once and ignores TERM, like a stuck browser.
var stubborn = os.Args[0] + " detach; while [ ! -s stray ]; do sleep 0.02; done"

func TestCancel(t *testing.T) {
	r := newRig(t)
	running := r.runq("test", stubborn+"; touch started; sleep 60")
	r.until("start", r.exists("started"))
	queued := r.runq("test", "touch ran")
	r.until("waiter", r.waiting(1))
	queued.Process.Signal(syscall.SIGTERM)
	if code := r.code(queued); code != 143 || r.exists("ran")() || !r.waiting(0)() {
		t.Fatal("cancel while waiting", code)
	}
	running.Process.Signal(syscall.SIGINT)
	if code := r.code(running); code != 130 || !gone(r.pid("stray"))() || !r.lockFree() {
		t.Fatal("cancel while running", code)
	}
}

func TestLeftovers(t *testing.T) {
	r := newRig(t)
	for class, stays := range map[string]bool{"browser": false, "build": true} {
		os.Remove(r.path("stray"))
		if code := r.code(r.runq(class, stubborn)); code != 0 {
			t.Fatal(class, code)
		}
		pid := r.pid("stray")
		if pid < 2 || gone(pid)() == stays {
			t.Fatalf("%s: process %d, want it left: %t", class, pid, stays)
		}
		if !r.lockFree() {
			t.Fatal(class, "a leftover process holds the queue")
		}
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// If runq is killed outright, the Mac stays taken until its command ends.
func TestSupervisorKilled(t *testing.T) {
	r := newRig(t)
	first := r.runq("test", "touch started; while [ ! -e go ]; do sleep 0.05; done; touch ended")
	r.until("start", r.exists("started"))
	first.Process.Kill()
	first.Wait()
	next := r.runq("test", "[ -e ended ]")
	time.Sleep(400 * time.Millisecond)
	if !r.waiting(1)() {
		t.Fatal("next job did not wait")
	}
	os.WriteFile(r.path("go"), nil, 0644)
	if code := r.code(next); code != 0 {
		t.Fatal("ran before the first ended", code)
	}
}

// Free is true only with nothing running, nothing waiting and room.
func TestFree(t *testing.T) {
	r := newRig(t)
	q := Queue{Lock: r.path("heavy.lock")}
	why := ""
	room := func(func(int) bool, bool) (string, error) { return why, nil }
	if !q.Free(room) {
		t.Error("an empty queue is not free")
	}
	why = "little memory"
	if q.Free(room) {
		t.Error("free without room")
	}
	why = ""
	running := r.runq("build", "touch started; sleep 30")
	r.until("it runs", r.exists("started"))
	if q.Free(room) {
		t.Error("free while a job runs")
	}
	t.Setenv(heldBy, strconv.Itoa(os.Getppid())) // as inside a job
	if !q.Free(room) {
		t.Error("a job inside another one would wait")
	}
	t.Setenv(heldBy, "")
	running.Process.Signal(syscall.SIGTERM)
	r.code(running)
	if !q.Free(room) {
		t.Error("not free after the job")
	}
}

func TestNoRoom(t *testing.T) {
	r := newRig(t)
	for _, room := range []string{"free memory is 19%, under 20%", "unreadable"} {
		os.WriteFile(r.path("room"), []byte(room), 0644)
		cmd := r.runq("build", "true")
		var job Job
		r.until("reason for "+room, func() bool {
			s, _ := (&Reader{Queue: r.q}).Read()
			if len(s.Waiting) != 1 || len(s.Running) != 0 {
				return false
			}
			job = s.Waiting[0]
			return job.Reason != ""
		})
		if room != "unreadable" && job.Reason != room || room == "unreadable" && job.Reason != "cannot read free memory" {
			t.Fatal(job)
		}
		os.Remove(r.path("room"))
		if code := r.code(cmd); code != 0 {
			t.Fatal(code)
		}
	}
	os.WriteFile(r.path("room"), []byte("load is high"), 0644)
	t.Setenv("RUNQ_TEST_WAIT", "200ms")
	if code := r.code(r.runq("build", "true")); code != 124 {
		t.Fatal("wait limit", code)
	}
}

// A server the command leaves behind must not keep the queue after runq was killed.
func TestSupervisorKilledServerLeft(t *testing.T) {
	r := newRig(t)
	first := r.runq("build", stubborn+"; touch started; while [ ! -e go ]; do sleep 0.05; done")
	r.until("start", r.exists("started"))
	defer syscall.Kill(r.pid("stray"), syscall.SIGKILL)
	first.Process.Kill()
	first.Wait()
	if s, err := (&Reader{Queue: r.q}).Read(); err != nil || len(s.Running) != 1 {
		t.Fatal("the page would say nothing runs", s, err)
	}
	os.WriteFile(r.path("go"), nil, 0644)
	t.Setenv("RUNQ_TEST_WAIT", "3s")
	if code := r.code(r.runq("build", "true")); code != 0 || gone(r.pid("stray"))() {
		t.Fatal("queue stuck, or server killed", code)
	}
}

// Waiters with other time zones and languages must keep each other's places.
func TestOtherZones(t *testing.T) {
	r := newRig(t)
	first := r.heavy("touch started; while [ ! -e go ]; do sleep 0.05; done")
	r.until("first job", r.exists("started"))
	var all []*exec.Cmd
	for i, env := range [][2]string{{"TZ", "UTC"}, {"LC_ALL", "de_DE.UTF-8"}, {"TZ", "Asia/Kolkata"}, {"LC_ALL", "C"}} {
		t.Run(env[1], func(t *testing.T) {
			t.Setenv(env[0], env[1])
			all = append(all, r.runq("build", fmt.Sprintf("echo %d >>order", i)))
		})
		r.until("waiter", r.waiting(i+1))
	}
	time.Sleep(200 * time.Millisecond)
	os.WriteFile(r.path("go"), nil, 0644)
	for _, cmd := range append(all, first) {
		if code := r.code(cmd); code != 0 {
			t.Fatal(code)
		}
	}
	if b, _ := os.ReadFile(r.path("order")); string(b) != "0\n1\n2\n3\n" {
		t.Fatalf("order %q", b)
	}
	if table, _ := processes(); true {
		started := table[os.Getpid()].started
		out, _ := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(os.Getpid())).Output()
		if want := strings.Join(strings.Fields(string(out)), " "); startText(started) != want {
			t.Fatalf("heavy.sh would drop the ticket: %q, ps says %q", startText(started), want)
		}
		if sameStart(startText(started+61), started) || sameStart("Di 22 Dez 20:00:01 2026", 0) {
			t.Fatal("a reused PID counts as alive")
		}
	}
}

// A waiter whose ticket vanished joins again at the end; it does not go ahead.
func TestLostTicket(t *testing.T) {
	r := newRig(t)
	first := r.runq("build", "touch started; while [ ! -e go ]; do sleep 0.05; done")
	r.until("start", r.exists("started"))
	a := r.runq("build", "echo a >>order")
	r.until("a", r.waiting(1))
	b := r.runq("build", "echo b >>order")
	r.until("b", r.waiting(2))
	paths, _ := filepath.Glob(filepath.Join(r.q.dir(), "*.ticket"))
	os.Remove(paths[1])
	r.until("a joined again", func() bool { p, _ := filepath.Glob(filepath.Join(r.q.dir(), "*.ticket")); return len(p) == 3 })
	os.WriteFile(r.path("go"), nil, 0644)
	for _, cmd := range []*exec.Cmd{first, a, b} {
		if code := r.code(cmd); code != 0 {
			t.Fatal(code)
		}
	}
	if got, _ := os.ReadFile(r.path("order")); string(got) != "b\na\n" {
		t.Fatalf("order %q", got)
	}
}

// A nested job must run even after the outer runq was killed, not wait for its own ancestor.
func TestNestedAfterKill(t *testing.T) {
	r := newRig(t)
	t.Setenv("RUNQ_TEST_WAIT", "2s")
	outer := r.runq("build", "touch started; while [ ! -e go ]; do sleep 0.05; done; RUNQ_TEST=build "+os.Args[0]+" /bin/sh -c 'touch inner'")
	r.until("start", r.exists("started"))
	outer.Process.Kill()
	outer.Wait()
	os.WriteFile(r.path("go"), nil, 0644)
	r.until("inner job", r.exists("inner"))
}

// While a command takes its time to stop, the lock and the page still say it runs.
func TestStopping(t *testing.T) {
	r := newRig(t)
	job := r.runq("test", "trap 'touch asked; sleep 0.2; touch stopped; exit 0' TERM; touch started; while :; do sleep 0.02; done")
	r.until("start", r.exists("started"))
	job.Process.Signal(syscall.SIGTERM)
	r.until("request", r.exists("asked"))
	s, err := (&Reader{Queue: r.q}).Read()
	if err != nil || len(s.Running) != 1 || len(s.Waiting) != 0 || r.lockFree() {
		t.Fatalf("while stopping: %+v %v", s, err)
	}
	if code := r.code(job); code != 143 || !r.exists("stopped")() || !r.lockFree() {
		t.Fatal(code)
	}
}

// checkouts makes repos of one name, as worktrees of one project are.
func (r rig) checkouts(n int) (dirs []string) {
	for i := range n {
		dir := filepath.Join(r.dir, strconv.Itoa(i), "repo")
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0755); err != nil {
			r.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	return dirs
}
func (r rig) runqIn(dir, class, script string) *exec.Cmd {
	r.Helper()
	cmd := exec.Command(os.Args[0], "/bin/sh", "-c", script)
	cmd.Env, cmd.Dir = append(os.Environ(), "RUNQ_TEST="+class), dir
	errs, _ := os.OpenFile(r.path("err"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	cmd.Stderr = errs
	if err := cmd.Start(); err != nil {
		r.Fatal(err)
	}
	r.Cleanup(func() { cmd.Process.Kill() })
	return cmd
}
func (r rig) state(running, waiting int) func() bool {
	return func() bool {
		s, err := (&Reader{Queue: r.q}).Read()
		return err == nil && len(s.Running) == running && len(s.Waiting) == waiting
	}
}

const small = "touch started; while [ ! -e ok ]; do sleep 0.05; done"

// With sharing off, small jobs run together only after a small run. A big one that waits is not passed, has the Mac alone, and then the
// small ones behind it go on. heavy.sh's jobs count as big and need no change for it.
func TestSmallTogether(t *testing.T) {
	for _, kind := range []string{"runq", "heavy.sh"} {
		t.Run(kind, func(t *testing.T) {
			r := newRig(t)
			r.q.Share("the old rules")
			dirs := r.checkouts(4)
			learn := r.runqIn(dirs[0], "test", small)
			r.until("first run", r.state(1, 0))
			second := r.runqIn(dirs[1], "test", small)
			time.Sleep(300 * time.Millisecond)
			if !r.state(1, 1)() {
				t.Fatal("a command of unknown size was not alone")
			}
			os.WriteFile(filepath.Join(dirs[0], "ok"), nil, 0644)
			if code := r.code(learn); code != 0 {
				t.Fatal(code)
			}
			long := r.q.history()[0] // so that it is small, but not always over in a moment
			long.Started -= 2 * moment
			r.q.finish(long)
			r.until("second starts", r.state(1, 0))
			third := r.runqIn(dirs[2], "test", small)
			r.until("two together", r.state(2, 0))

			script := "[ $(ls -d ../*/repo/alone " + r.dir + "/alone 2>/dev/null | wc -l) = 0 ] && touch " + r.dir + "/big; while [ ! -e " + r.dir + "/end ]; do sleep 0.05; done; rm " + r.dir + "/big # make"
			var big *exec.Cmd
			if kind == "runq" {
				big = r.runqIn(dirs[0], "build", script)
			} else {
				big = r.heavy(script)
			}
			r.until("big waits", r.state(2, 1))
			behind := r.runqIn(dirs[3], "test", small)
			r.until("small waits behind it", r.state(2, 2))
			os.WriteFile(filepath.Join(dirs[1], "ok"), nil, 0644)
			if code := r.code(second); code != 0 {
				t.Fatal(code)
			}
			time.Sleep(400 * time.Millisecond)
			if !r.state(1, 2)() || r.exists("big")() {
				t.Fatal("something passed the big job, or it did not wait for the small one")
			}
			os.WriteFile(filepath.Join(dirs[2], "ok"), nil, 0644)
			if code := r.code(third); code != 0 {
				t.Fatal(code)
			}
			r.until("big runs", r.exists("big"))
			time.Sleep(300 * time.Millisecond)
			if !r.state(1, 1)() {
				t.Fatal("the big job is not alone")
			}
			os.WriteFile(r.path("end"), nil, 0644)
			os.WriteFile(filepath.Join(dirs[3], "ok"), nil, 0644)
			if a, b := r.code(big), r.code(behind); a != 0 || b != 0 || !r.lockFree() {
				t.Fatal(a, b)
			}
		})
	}
}

// Reasons to keep a small job waiting beside another.
func TestSmallApart(t *testing.T) {
	r := newRig(t)
	r.q.Share("the old rules")
	dirs := r.checkouts(3)
	os.WriteFile(filepath.Join(dirs[2], "ok"), nil, 0644)
	if code := r.code(r.runqIn(dirs[2], "test", small)); code != 0 {
		t.Fatal(code)
	}
	first := r.runqIn(dirs[0], "test", small)
	measured := func() bool { s, _ := (&Reader{Queue: r.q}).Read(); return len(s.Running) == 1 && s.Running[0].Measured }
	r.until("first", measured)
	refused := func(dir, script, want string) {
		t.Helper()
		cmd := r.runqIn(dir, "test", script)
		got := ""
		r.until("reason: "+want, func() bool {
			s, _ := (&Reader{Queue: r.q}).Read()
			if len(s.Waiting) == 1 {
				got = s.Waiting[0].Reason
			}
			return got != ""
		})
		if got != want {
			t.Errorf("%q, not %q", got, want)
		}
		cmd.Process.Signal(syscall.SIGTERM)
		r.code(cmd)
	}
	refused(dirs[0], small, "another job of this checkout is running")
	refused(dirs[1], small+" # ui.mjs", "a heavy job is running")
	os.WriteFile(r.path("room-beside"), []byte("free memory is 39%, under 40%"), 0644)
	refused(dirs[1], small, "free memory is 39%, under 40%")
	os.Remove(r.path("room-beside"))
	first.Process.Kill()
	first.Wait()
	refused(dirs[1], small, "a job whose runq was killed still runs, and nothing measures it")
	os.WriteFile(filepath.Join(dirs[0], "ok"), nil, 0644)
	r.until("queue empty", r.state(0, 0))

	t.Setenv("RUNQ_TEST_WINDOW", "1h")
	os.Remove(filepath.Join(dirs[0], "ok"))
	r.runqIn(dirs[0], "test", small)
	r.until("another", r.state(1, 0))
	refused(dirs[1], small, "a job has just started; measuring it first")
}

// If runq is killed, its small job still keeps big ones out, and stays on the page.
func TestSmallSupervisorKilled(t *testing.T) {
	r := newRig(t)
	r.q.Share("the old rules")
	dirs := r.checkouts(3)
	os.WriteFile(filepath.Join(dirs[2], "ok"), nil, 0644)
	r.code(r.runqIn(dirs[2], "test", small))
	first := r.runqIn(dirs[0], "test", small)
	r.until("first", r.state(1, 0))
	second := r.runqIn(dirs[1], "test", small)
	r.until("both", r.state(2, 0))
	first.Process.Kill()
	first.Wait()
	os.WriteFile(filepath.Join(dirs[1], "ok"), nil, 0644)
	if code := r.code(second); code != 0 {
		t.Fatal(code)
	}
	big := r.heavy("touch big")
	r.until("big waits", r.state(1, 1))
	time.Sleep(300 * time.Millisecond)
	if r.exists("big")() {
		t.Fatal("ran beside the orphaned job")
	}
	os.WriteFile(filepath.Join(dirs[0], "ok"), nil, 0644)
	if code := r.code(big); code != 0 || !r.exists("big")() {
		t.Fatal(code)
	}
}

// Job files that name no holder, an older runq's or one for another machine, do not hold the queue.
func TestJobFilesWithoutHolder(t *testing.T) {
	r := newRig(t)
	dirs := r.checkouts(2)
	os.WriteFile(filepath.Join(dirs[0], "ok"), nil, 0644)
	if code := r.code(r.runqIn(dirs[0], "test", small)); code != 0 {
		t.Fatal(code)
	}
	os.WriteFile(filepath.Join(r.q.dir(), "jobs", "999999.json"), fmt.Appendf(nil, `{"pid":999999,"project":"old","started_at":%d}`, time.Now().Unix()), 0644)
	r.q.save(Job{PID: 999998, Project: "old", Started: time.Now().Unix()})
	r.q.Leave("workstation", "test", r.dir, []string{"bun", "test"})
	s, err := (&Reader{Queue: r.q}).Read()
	if err != nil || len(s.Running) != 0 || len(s.Away) != 1 || s.Away[0].On != "workstation" {
		t.Fatalf("%+v %v", s, err)
	}
	// The same process, now with a job that waits for a server: on the page, but in nobody's way.
	job := r.q.Leave("", "browser", r.dir, []string{"bun", "x"})
	job.Image = "i"
	r.q.Move(&job, "", "no server is free")
	if s, _ = (&Reader{Queue: r.q}).Read(); len(s.Away) != 0 || len(s.Waiting) != 1 || s.Waiting[0].Reason != "no server is free" {
		t.Fatalf("%+v", s)
	}
	r.q.Move(&job, "homelab", "")
	if s, _ = (&Reader{Queue: r.q}).Read(); len(s.Away) != 1 || len(s.Waiting) != 0 || s.Away[0].On != "homelab" {
		t.Fatalf("%+v", s)
	}
	r.runqIn(dirs[1], "test", small)
	r.until("a small job starts", r.state(1, 0))
}

// A small run that starts a compiler says nothing about the next one, which starts alone.
func TestBigIsRemembered(t *testing.T) {
	r := newRig(t)
	self, _ := os.ReadFile(os.Args[0])
	os.WriteFile(r.path("rustc"), self, 0755)
	// The second becomes the compiler in place, after it was seen under another name.
	os.WriteFile(r.path("script"), []byte("./rustc stray & sleep 0.6; kill -9 $!"), 0755)
	os.WriteFile(r.path("exec"), []byte("sleep 0.4; (sleep 0.6; kill -9 $$) & exec ./rustc stray"), 0755)
	for i, run := range []string{". ./script", "/bin/sh ./exec; true"} {
		for range 2 {
			if code := r.code(r.runq("build", run)); code != 0 {
				t.Fatal(code)
			}
		}
		if j := r.q.history()[2*i+1]; j.Starts != "rustc" || j.Big != "" || j.Light || j.PeakMB == 0 {
			t.Fatalf("%+v", j)
		}
	}
}
func TestAlone(t *testing.T) {
	ran := func(key, outcome, big string) Job { return Job{Key: key, Started: 1, Outcome: outcome, Big: big} }
	history := []Job{ran("a", "finished", ""), ran("b", "finished", "4.4 cores"), ran("b", "finished", ""), ran("c", "failed", ""), {Key: "d", Outcome: "cancelled"}}
	for key, light := range map[string]bool{"a": true, "b": false, "c": false, "d": false, "new": false} {
		if got := alone(Job{Key: key, Class: "test"}, []string{"x"}, history) == ""; got != light {
			t.Errorf("%s: light %t", key, got)
		}
	}
	if alone(Job{Key: "a", Class: "browser"}, []string{"x"}, history) == "" {
		t.Error("a browser check ran beside another job")
	}
	// A build with nothing to do is small, so its command alone keeps it out.
	for _, argv := range [][]string{{"/opt/bin/ninja"}, {"go", "test", "./..."}, {"nice", "cargo", "test"}, {"sh", "-c", "cd x&&swift build"}, {"env", "A=1", "xcodebuild"}} {
		if alone(Job{Key: "a", Class: "build"}, argv, history) == "" {
			t.Errorf("%q is light", argv)
		}
	}
	for command, want := range map[string]bool{
		"bun test tests/web": true, "bun --bun test": true, "bun test --parallel=8": false, "node node_modules/.bin/playwright test": false,
		"swift test": false, "go test ./...": false, "cargo test": false, "bun run build": false, "xcodebuild test": false,
		"bun run test": false, "/tmp/heavy.test -test.v": false, "java x test": false, "ruby x test": false, "bun x.ts test": false,
		"python3 -m pytest tests": true, "node /r/node_modules/.bin/vitest run": true, "/Users/x/.bun/bin/bun test": true,
	} {
		if got := plainTests(strings.Fields(command)); got != want {
			t.Errorf("%q: %t", command, got)
		}
	}
	if !plainTests([]string{"bash", "-c", `exec bun test >"$1" 2>&1`, "_", "/tmp/x"}) {
		t.Error("the checks repo's test part")
	}
	for _, script := range []string{"bun test >x & swift build", "swift build; bun test", "bun test && swift build", "bun test\nswift build"} {
		if plainTests([]string{"bash", "-c", script}) {
			t.Errorf("%q is not only tests", script)
		}
	}
}
func TestKey(t *testing.T) {
	r := newRig(t)
	dirs := r.checkouts(2)
	key := func(dir string, argv ...string) string {
		j := Job{Project: "repo", Class: "test"}
		j.describeCommand(dir, argv)
		return j.Key
	}
	a, b := dirs[0], dirs[1]
	if key(a, "bash", "-c", "exec bun test", "_", "/var/folders/x/T//ts.1", a+"/n") != key(b, "bash", "-c", "exec bun test", "_", "/var/folders/x/T//ts.2", b+"/n") {
		t.Error("one command in two checkouts has two keys")
	}
	build := func(tmp string) string { // the checks repo's build part
		return key(a, "env", "-u", "CF_API_TOKEN", "HOME="+tmp+"/home", "LOG="+tmp+"/logs", "bash", "-c", `exec bun run build >"$1" 2>&1`, "_", tmp+"/log")
	}
	if build("/var/folders/x/T//ts.1") != build("/var/folders/x/T//ts.2") {
		t.Error("a variable that names a temporary folder gives a command two keys")
	}
	if key(a, "bash", "/tmp/a.sh") == key(a, "bash", "/tmp/b.sh") || key(a, "bun", "--bun", "/tmp/a.ts") == key(a, "bun", "--bun", "/tmp/b.ts") || key(a, "env", "X=1", "bash", "/tmp/a.sh") == key(a, "env", "X=1", "bash", "/tmp/b.sh") {
		t.Error("two scripts have one key")
	}
	if key(a, "/tmp/x/tool") == key(a, "/tmp/y/other") || key(a+"/p", "./run.sh") == key(a+"/q", "./run.sh") {
		t.Error("two programs have one key")
	}
}
func TestSeconds(t *testing.T) {
	for text, want := range map[string]float64{"0:04.50": 4.5, "123:04.00": 7384, "1:02:03": 3723} {
		if got := seconds(text); got != want {
			t.Errorf("%s: %f", text, got)
		}
	}
}

func TestHeavyTool(t *testing.T) {
	for command, want := range map[string]bool{
		"/usr/bin/xcodebuild -scheme x": true, "go test ./...": true, "/opt/go/bin/go mod download": true, "/x/rustc --crate-name a": true,
		"/go/pkg/tool/darwin_arm64/compile -o x": true, "bazel build //x": true,
		"sh -c sleep /tmp/bazel-demo": false, "bazel(repo) --max_idle_secs=1": false, "zsh -c runq run -- xcodebuild": false, "go version": false, "go mod tidy": false, "": false,
	} {
		if _, got := heavyTool(command); got != want {
			t.Errorf("%q: %t", command, got)
		}
	}
}

// Real processes under the names that matter, each started the way it is on this Mac.
func TestOutside(t *testing.T) {
	r := newRig(t)
	self, _ := os.ReadFile(os.Args[0])
	as := func(name string, args ...string) (pid, child int) {
		t.Helper()
		dir := t.TempDir()
		for _, n := range []string{name, "Google Chrome"} {
			if err := os.WriteFile(filepath.Join(dir, n), self, 0755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("./"+name, args...)
		cmd.Dir = dir
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		r.until(name+" started", func() bool {
			b, _ := os.ReadFile(filepath.Join(dir, "stray"))
			child, _ = strconv.Atoi(string(b))
			return child > 0
		})
		t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL); cmd.Process.Kill() })
		return cmd.Process.Pid, child
	}
	what := func(pid int, age int64, skip bool) string {
		t.Helper()
		table, err := processes()
		if err != nil {
			t.Fatal(err)
		}
		p := table[pid]
		p.started -= age
		table[pid] = p
		found, err := outside(table, func(p int) bool { return skip && p == pid })
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range found {
			if l.pid == pid {
				return l.what
			}
		}
		return ""
	}
	check := func(name, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %q, not %q", name, got, want)
		}
	}
	script, chrome := as("bun", "launch", "--headless", "--remote-debugging-pipe", "stray")
	check("test browser", what(script, 0, false), "test browser")
	check("a waiter's own script", what(script, 0, true), "")
	syscall.Kill(script, syscall.SIGKILL)
	r.until("script gone", gone(script))
	check("browser whose script is gone", what(chrome, 0, false)+what(script, 0, false), "")

	person, chrome := as("bun", "launch", "stray")
	check("browser of a person", what(person, 0, false)+what(chrome, 0, false), "")
	agent, chrome := as("t3", "launch", "--headless", "stray")
	check("browser of an agent's app", what(agent, 0, false)+what(chrome, 0, false), "")
	server, _ := as("node", "launch", "--headless", "playwright-mcp", "stray")
	check("browser of an agent's tool server", what(server, 0, false), "")
	search, _ := as("rg", "--headless", "stray")
	check("search for the flag", what(search, 0, false), "")

	small, _ := as("bun", "--bun", "test", "stray")
	check("small test program", what(small, 0, false), "")
	defer func(old int64) { testMemory = old }(testMemory)
	testMemory = 1 << 20
	check("large test program", what(small, 0, false), "test program")
	check("left open", what(small, 7200, false), "")
}
func TestTestProgram(t *testing.T) {
	for command, want := range map[string]bool{
		"bun --bun test tests/web": true, "node /r/node_modules/.bin/vitest run": true, "node /r/node_modules/playwright/cli.js test": true,
		"/usr/bin/python3 -m pytest x": true, "/tmp/go-build1/b001/queue.test -test.v": true, "Python /x/bin/pytest": true,
		"bun run dev --filter test": false, "node server.js": false, "node /x/playwright-mcp/cli.js": false, "rg test": false, "zsh -c bun test": false, "": false,
	} {
		if got := testProgram(command); got != want {
			t.Errorf("%q: %t", command, got)
		}
	}
}

func TestNested(t *testing.T) {
	r := newRig(t)
	t.Setenv("RUNQ_TEST_WAIT", "2s")
	inner := "RUNQ_TEST=browser RUNQ_TEST_LIMIT=500ms " + os.Args[0] + " /bin/sh -c '" + stubborn + "; sleep 30'"
	if code := r.code(r.runq("build", inner)); code != 124 || !gone(r.pid("stray"))() {
		t.Fatal("inner limit and clean-up", code)
	}
	if code := r.code(r.runq("build", os.Args[0]+" /bin/sh -c 'exit 9'")); code != 9 {
		t.Fatal(code)
	}
}

// The page shows both kinds of job, and never an argument.
func TestReader(t *testing.T) {
	r := newRig(t)
	os.Mkdir(r.path(".git"), 0755)
	r.heavy("touch started; while [ -e started ]; do sleep 0.05; done # secret-argument") // ends with the folder
	r.until("start", r.exists("started"))
	r.runq("browser", "true # secret-argument")
	r.until("waiter", r.waiting(1))
	r.until("reason", func() bool { s, _ := (&Reader{Queue: r.q}).Read(); return s.Waiting[0].Reason != "" })
	s, err := (&Reader{Queue: r.q}).Read()
	project := filepath.Base(r.dir)
	if err != nil || len(s.Running) != 1 || s.Running[0].Project != project || s.Running[0].Started == 0 || s.Waiting[0].Project != project || s.Waiting[0].Class != "browser" || s.Waiting[0].Queued == 0 {
		t.Fatalf("%+v %+v %v", s.Running, s.Waiting, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", s), "secret-argument") {
		t.Fatal("argument shown")
	}
}

func TestProject(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "repo/.git/worktrees/w"), 0755)
	os.MkdirAll(filepath.Join(dir, "hash/sub"), 0755)
	os.WriteFile(filepath.Join(dir, "hash/.git"), []byte("gitdir: "+dir+"/repo/.git/worktrees/w\n"), 0644)
	if a, b := Project(filepath.Join(dir, "repo")), Project(filepath.Join(dir, "hash/sub")); a != "repo" || b != "repo" {
		t.Fatal(a, b)
	}
}

func TestShort(t *testing.T) {
	for _, c := range []struct {
		memory int
		load   float64
		beside bool
		want   string
	}{
		{25, 15, false, ""}, {19, 1, false, "free memory is 19%, under 20%"}, {80, 21, false, "load is 21 on 10 cores, over 20"},
		{70, 6, true, ""}, {39, 1, true, "free memory is 39%, under 40%"}, {80, 11, true, "load is 11 on 10 cores, over 10"},
	} {
		if got := short(c.memory, c.load, 10, c.beside); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

func TestInTheWay(t *testing.T) {
	test, build := loose{1, outsideTest}, loose{2, "xcodebuild"}
	for name, c := range map[string]struct {
		found  []loose
		memory int
		load   float64
		pid    int
	}{
		"nothing": {nil, 10, 30, 0}, "tests, and room": {[]loose{test, test}, 70, 6, 0}, "tests, little memory": {[]loose{test}, 39, 1, 1},
		"tests, busy": {[]loose{test}, 80, 11, 1}, "a build": {[]loose{test, build}, 90, 1, 2},
	} {
		if got, why := inTheWay(c.found, c.memory, c.load, 10); got.pid != c.pid || (why == "") != (c.pid == 0) {
			t.Errorf("%s: %v %q", name, got, why)
		}
	}
}

func TestQuick(t *testing.T) {
	run := func(seconds int64, outcome string) Job {
		return Job{Key: "k", Started: 100, Finished: 100 + seconds, Outcome: outcome}
	}
	away := run(900, "finished")
	away.On = "workstation"
	for name, c := range map[string]struct {
		runs []Job
		want bool
	}{
		"three":            {[]Job{run(4, "finished"), run(30, "failed"), run(5, "finished")}, true},
		"two":              {[]Job{run(4, "finished"), run(4, "finished")}, false},
		"once long":        {[]Job{run(31, "finished"), run(4, "finished"), run(4, "finished"), run(4, "finished")}, false},
		"cancelled":        {[]Job{run(4, "finished"), run(4, "finished"), run(4, "cancelled")}, false},
		"long on a server": {[]Job{run(4, "finished"), run(4, "finished"), away, run(4, "finished")}, true},
	} {
		if got := quick("k", c.runs); got != c.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// A job that is always over in a moment passes one that waits, three times, and then no more.
func TestQuickPasses(t *testing.T) {
	r := newRig(t)
	short := "echo short >>" + r.path("order")
	for range 3 {
		if r.code(r.runq("build", short)) != 0 {
			t.Fatal("a first run")
		}
	}
	os.Remove(r.path("order"))
	hold := r.runq("build", "touch started; while [ ! -e go ]; do sleep 0.05; done")
	r.until("start", r.exists("started"))
	large := r.runq("browser", "echo large >>"+r.path("order")+" # ui.mjs")
	r.until("the large one waits", r.waiting(1))
	time.Sleep(1100 * time.Millisecond) // the queue keeps whole seconds
	all := []*exec.Cmd{hold, large}
	for i := range 5 {
		all = append(all, r.runq("build", short))
		r.until("a short one waits", r.waiting(i+2))
	}
	os.WriteFile(r.path("go"), nil, 0644)
	for _, cmd := range all {
		r.code(cmd)
	}
	if b, _ := os.ReadFile(r.path("order")); string(b) != "short\nshort\nshort\nlarge\nshort\nshort\n" {
		t.Fatalf("order %q", b)
	}
}
