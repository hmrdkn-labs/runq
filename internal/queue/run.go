package queue

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	heldBy = "RUNQ_HELD_BY" // PID of the holder whose turn it is
	jobTag = "RUNQ_JOB"     // unique per job, to find processes that detached
)

type Options struct {
	Class       string
	Limit       time.Duration // for the command
	QueueLimit  time.Duration // for the wait; 0 waits as long as it takes
	Poll, Grace time.Duration
	Window      time.Duration // how long a light job is measured before another may join it
	// Blocked says why this Mac has no room now, for a job alone or for one more beside others.
	Blocked func(skip func(pid int) bool, beside bool) (string, error)
	Log     io.Writer
}

var free = regexp.MustCompile(`free percentage: (\d+)%`)

// Room holds the job back while memory, disk or processor is short, or an unqueued heavy job runs.
// A measurement that fails also holds it back, and says so.
func Room(skip func(pid int) bool, beside bool) (string, error) {
	out, err := output("memory_pressure", "-Q")
	m := free.FindSubmatch(out)
	if err != nil || m == nil {
		return "", errors.New("cannot read free memory")
	}
	memory, _ := strconv.Atoi(string(m[1]))
	var disk unix.Statfs_t
	if err = unix.Statfs("/System/Volumes/Data", &disk); err != nil {
		return "", fmt.Errorf("cannot read free disk space: %w", err)
	}
	if gb := disk.Bavail * uint64(disk.Bsize) / 1e9; gb < 40 {
		return fmt.Sprintf("free disk space is %d GB, under 40 GB", gb), nil
	}
	cores, err := unix.SysctlUint32("hw.ncpu")
	if err != nil {
		return "", fmt.Errorf("cannot read the core count: %w", err)
	}
	out, err = output("sysctl", "-n", "vm.loadavg")
	var load float64
	if _, e := fmt.Sscanf(string(out), "{ %f", &load); err != nil || e != nil {
		return "", errors.New("cannot read the load")
	}
	if reason := short(memory, load, cores, beside); reason != "" {
		return reason, nil
	}
	table, err := processes()
	if err != nil {
		return "", err
	}
	found, err := outside(table, skip)
	if err != nil || len(found) == 0 {
		return "", err
	}
	if job, reason := inTheWay(found, memory, load, cores); reason != "" {
		return fmt.Sprintf("%s: %s, %s (process %d)", reason, Project(cwd(job.pid)), job.what, job.pid), nil
	}
	return "", nil
}

// inTheWay names the job outside the queue that holds everyone back. A test program counts like a
// small job: with room for one more it does not.
func inTheWay(found []loose, memory int, load float64, cores uint32) (loose, string) {
	for _, l := range found {
		if l.what != outsideTest {
			return l, "another heavy job runs outside the queue"
		}
	}
	if reason := short(memory, load, cores, true); reason != "" && len(found) > 0 {
		return found[0], reason + ", and tests run outside the queue"
	}
	return loose{}, ""
}

// short says what is short for one more job. Beside another one it needs more room.
func short(memory int, load float64, cores uint32, beside bool) string {
	least, most := 20, 2*cores
	if beside {
		least, most = 40, cores
	}
	if memory < least {
		return fmt.Sprintf("free memory is %d%%, under %d%%", memory, least)
	}
	if load > float64(most) {
		return fmt.Sprintf("load is %.0f on %d cores, over %d", load, cores, most)
	}
	return ""
}

// Run waits its turn, runs argv alone, cleans up and returns the exit code: the command's own, 124
// after a time limit, 128 plus the signal after an interrupt.
func (q Queue) Run(argv []string, o Options) int {
	// The checks repo tells these lines from a tool's own errors by the prefix: keep it.
	say := func(format string, a ...any) { fmt.Fprintf(o.Log, "runq: "+format+"\n", a...) }
	path, err := exec.LookPath(argv[0])
	if err != nil {
		say("%v", err)
		return 127
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)

	// A queued job that starts another through runq already has the Mac; waiting would deadlock.
	if outer, _ := strconv.Atoi(os.Getenv(heldBy)); outer > 1 {
		if table, e := processes(); e == nil && under(table, os.Getpid(), outer) {
			_, code := supervise(command(path, argv), o, signals, say, &usage{window: o.Window}, func(int) {}, func() {})
			return code
		}
	}
	here, _ := os.Getwd()
	job := Job{PID: os.Getpid(), Project: Project(here), Class: o.Class, Command: filepath.Base(argv[0]), Queued: time.Now().Unix()}
	job.describeCommand(here, argv)
	place, err := q.take(job.PID)
	if err != nil {
		say("cannot join the queue: %v", err)
		return 1
	}
	defer func() { os.Remove(place) }()
	q.save(job)
	end := func(outcome string, code int) int {
		job.Finished, job.Outcome, job.Exit, job.Reason = time.Now().Unix(), outcome, code, ""
		q.finish(job)
		return code
	}

	var deadline <-chan time.Time
	if o.QueueLimit > 0 {
		deadline = time.After(o.QueueLimit)
	}
	var lock *os.File
	for {
		reason := ""
		// Looked up on every turn: another run of this command may have ended meanwhile.
		history := q.history()
		job.Light = alone(job, argv, history) == ""
		lock, reason, err = q.admit(place, job, history, o)
		if err == errLost {
			// Something removed the ticket. Joining again at the end is fair; going ahead is not.
			if place, err = q.take(job.PID); err == nil {
				continue
			}
		}
		if err != nil {
			reason = err.Error()
		}
		if lock != nil {
			break
		}
		if reason != job.Reason {
			// Say it once per kind of reason: the numbers in it change on every look.
			if kind(reason) != kind(job.Reason) {
				say("waiting: %s", reason)
			}
			job.Reason = reason
			q.save(job)
		}
		select {
		case s := <-signals:
			return end("cancelled", 128+int(s.(syscall.Signal)))
		case <-deadline:
			say("gave up after waiting %s", o.QueueLimit)
			return end("gave up waiting", 124)
		case <-time.After(o.Poll):
		}
	}
	defer lock.Close()
	select {
	case s := <-signals: // it came while the Mac was being measured
		return end("cancelled", 128+int(s.(syscall.Signal)))
	default:
	}

	job.Content = content(Checkout(here))
	self, err := os.Executable()
	if err != nil {
		say("%v", err)
		return end("failed to start", 126)
	}
	cmd := command(self, append([]string{"runq", HoldArg, path}, argv...))
	cmd.ExtraFiles = []*os.File{lock}
	used := usage{window: o.Window}
	outcome, code := supervise(cmd, o, signals, say, &used, func(pid int) {
		// The holder's PID, which stays right if this process is killed.
		lock.Truncate(0)
		lock.WriteAt(fmt.Appendf(nil, "%d\n", pid), 0)
		job.Holder, job.Started, job.Reason = pid, time.Now().Unix(), ""
		q.save(job)
	}, func() {
		job.Big, job.Measured = used.big, used.measured
		q.save(job)
	})
	job.PeakMB, job.Cores = used.peak, math.Round(used.cores*10)/10
	end(outcome, code) // before the next one may start, which decides by what is known of the last ones
	syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return code
}

// HoldArg makes this program the holder: it runs the command and keeps the lock exactly as long.
// If runq itself is killed, the Mac stays taken until the command ends, and no longer: the command
// does not inherit the lock, so a server it leaves behind cannot block the queue.
const HoldArg = "hold"

func Hold(args []string) int {
	syscall.CloseOnExec(3)
	// Outlive a request to stop: the lock must stay until the command has really ended. The command
	// itself gets the default handling, because caught signals are reset when it starts.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	cmd := command(args[0], args[1:])
	// Nested jobs look for their holder, which is still there if runq was killed.
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%d", heldBy, os.Getpid()))
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "runq:", err)
		return 126
	}
	return exitCode(cmd.Wait())
}
func command(path string, argv []string) *exec.Cmd {
	cmd := exec.Command(path, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = os.Environ()
	return cmd
}

// supervise runs cmd to its end, its limit or a signal, and cleans up what it started. It calls
// learned when the job has been measured, and when it turns out to be big.
func supervise(cmd *exec.Cmd, o Options, signals <-chan os.Signal, say func(string, ...any), used *usage, started func(pid int), learned func()) (string, int) {
	id := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	// A nested job keeps the outer job's tag, so the outer one still finds everything.
	cmd.Env = append(cmd.Env, jobTag+"="+strings.TrimPrefix(os.Getenv(jobTag)+","+id, ","))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // so the whole group can be found
	if err := cmd.Start(); err != nil {
		say("%v", err)
		return "failed to start", 126
	}
	started(cmd.Process.Pid)
	family := newFamily(cmd.Process.Pid, id)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	limit := time.After(o.Limit)
	// Often, because a program that hides its environment, as Chrome does, is found only by being
	// seen while its parent is still alive.
	look := time.NewTicker(100 * time.Millisecond)
	defer look.Stop()
	for {
		select {
		case <-look.C:
			table := family.look()
			big, measured := used.big, used.measured
			if used.look(family.members, table); used.big != big || used.measured != measured {
				learned()
			}
		case err := <-done:
			// Browsers left behind take memory from every later job. Build servers are left on purpose.
			if o.Class == "browser" {
				family.end(o.Grace, nil)
			}
			if code := exitCode(err); code != 0 {
				return "failed", code
			}
			return "finished", 0
		case s := <-signals:
			family.end(o.Grace, done)
			return "cancelled", 128 + int(s.(syscall.Signal))
		case <-limit:
			say("stopped after %s, the limit for one job", o.Limit)
			family.end(o.Grace, done)
			return "timed out", 124
		}
	}
}
func exitCode(err error) int {
	var e *exec.ExitError
	if err == nil {
		return 0
	}
	if !errors.As(err, &e) {
		return 1
	}
	if w, ok := e.Sys().(syscall.WaitStatus); ok && w.Signaled() {
		return 128 + int(w.Signal())
	}
	return e.ExitCode()
}

var digits = regexp.MustCompile(`\d+`)

func kind(reason string) string { return digits.ReplaceAllString(reason, "") }

var errLost = errors.New("the ticket is gone")

// admit returns the held lock when it is this ticket's turn and the Mac has room, else the reason.
func (q Queue) admit(place string, job Job, history []Job, o Options) (*os.File, string, error) {
	table, err := processes()
	if err != nil {
		return nil, "", err
	}
	all, running := q.tickets(table, true), q.running(table)
	// A running job keeps its ticket. Only one of the others may start, whatever its size, so small
	// jobs never pass a big one, unless they are over in a moment.
	waiting := slices.DeleteFunc(slices.Clone(all), func(t ticket) bool {
		return t.path != place && slices.ContainsFunc(running, func(r Job) bool { return r.PID == t.pid })
	})
	turn := q.next(waiting, history, running)
	switch i := slices.IndexFunc(waiting, func(t ticket) bool { return t.path == place }); {
	case i < 0:
		return nil, "", errLost
	case i < turn:
		return nil, "a job that takes a moment goes first", nil
	case i > turn:
		return nil, fmt.Sprintf("%d ahead in the queue", i), nil
	}
	if job.Light {
		if reason := beside(job, running, table); reason != "" {
			return nil, reason, nil
		}
	}
	lock, err := q.lock(job.Light)
	if err == errTaken {
		return nil, err.Error(), nil
	}
	if err != nil {
		return nil, "", err
	}
	if !slices.Equal(q.history(), history) { // a job ended meanwhile: decide again with what it tells
		lock.Close()
		return nil, errTaken.Error(), nil
	}
	// Waiters, and the shells that started them, may name a heavy tool without running it. What the
	// running jobs started has its turn.
	reason, err := o.Blocked(func(pid int) bool {
		return slices.ContainsFunc(all, func(t ticket) bool { return under(table, t.pid, pid) }) ||
			slices.ContainsFunc(running, func(r Job) bool { return under(table, pid, r.Holder) })
	}, len(running) > 0)
	if err == nil && reason == "" {
		if err = lock.Truncate(0); err == nil {
			_, err = lock.WriteAt(fmt.Appendf(nil, "%d\n", os.Getpid()), 0)
		}
		if err == nil {
			return lock, "", nil
		}
	}
	lock.Close()
	return nil, reason, err
}

// family is every process a command started, including those that left its group or lost their
// parent, as headless browsers do. The start time guards against a reused PID.
type family struct {
	root    int
	tag     []byte
	members map[int]int64
}

func newFamily(root int, tag string) *family {
	f := &family{root, []byte(tag), map[int]int64{}}
	if table, err := processes(); err == nil {
		if p, ok := table[root]; ok {
			f.members[root] = p.started
		}
	}
	f.look()
	return f
}
func (f *family) look() map[int]process {
	table, err := processes()
	if err != nil {
		return nil
	}
	for pid, started := range f.members {
		if p, ok := table[pid]; !ok || p.started != started {
			delete(f.members, pid)
		}
	}
	// The group is the job's while a known member is in it. After that its number may be reused.
	ours := false
	for pid := range f.members {
		ours = ours || table[pid].group == f.root
	}
	for grown := true; grown; {
		grown = false
		for pid, p := range table {
			if _, known := f.members[pid]; known {
				continue
			}
			_, child := f.members[p.parent]
			if child || ours && p.group == f.root {
				f.members[pid] = p.started
				grown = true
			}
		}
	}
	return table
}

// lookEverywhere also finds members that detached between two looks, by the job's tag in their
// environment. Apple's programs and Chrome hide theirs, so it adds to look and does not replace it.
func (f *family) lookEverywhere() {
	table := f.look()
	for pid, p := range table {
		if _, known := f.members[pid]; known || pid == os.Getpid() {
			continue
		}
		if b, err := unix.SysctlRaw("kern.procargs2", pid); err == nil && bytes.Contains(b, f.tag) {
			f.members[pid] = p.started
		}
	}
}
func (f *family) signal(s syscall.Signal) {
	f.lookEverywhere()
	for pid := range f.members {
		syscall.Kill(pid, s)
	}
}

// end asks the family to stop, forces it after grace, and returns once it is gone.
func (f *family) end(grace time.Duration, done <-chan error) {
	f.signal(syscall.SIGTERM)
	force := time.Now().Add(grace)
	for range 1200 {
		if f.look(); len(f.members) == 0 {
			// A member may have detached a child while it was stopping.
			if f.lookEverywhere(); len(f.members) == 0 {
				break
			}
			f.signal(syscall.SIGTERM)
		}
		if time.Now().After(force) {
			f.signal(syscall.SIGKILL)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if done != nil {
		<-done
	}
}
