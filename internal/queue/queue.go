// Package queue is the Mac's one queue for heavy jobs. It shares its files with the checks repo's
// checks/lib/heavy.sh, so both kinds of waiter are served in one order:
//
//	heavy.lock                 flock held while a job runs, shared by light ones; holds a job's PID
//	heavy.lock.queue/*.ticket  one numbered ticket per waiter: "<pid> <ps lstart>"
//	heavy.lock.queue/next      last number given, guarded by next.lock
//
// runq adds, and heavy.sh ignores, jobs/<pid>.run and history.jsonl. The first runq wrote
// <pid>.json there and deletes those of dead runqs, also when their job still runs.
package queue

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	historySize = 1000 // enough to know a command again after a day
	recentSize  = 300  // of them for the page
)

// Job is what the page and `runq status` may show. It never holds arguments or environment.
type Job struct {
	PID      int    `json:"pid"`
	Project  string `json:"project"`
	Class    string `json:"class,omitempty"`
	Command  string `json:"command"`
	Reason   string `json:"reason,omitempty"`
	Queued   int64  `json:"queued_at,omitempty"`
	Started  int64  `json:"started_at,omitempty"`
	Finished int64  `json:"finished_at,omitempty"`
	Outcome  string `json:"outcome,omitempty"`
	Exit     int    `json:"exit_code"`

	On       string  `json:"on,omitempty"`       // the other machine it runs on, without a turn here
	Image    string  `json:"image,omitempty"`    // it runs, or tries to, in this VM image
	Holder   int     `json:"holder,omitempty"`   // the process that has the lock
	Key      string  `json:"key,omitempty"`      // the same for one command in every checkout
	Checkout string  `json:"checkout,omitempty"` // a hash of its folder
	Content  string  `json:"content,omitempty"`  // a hash of its files when the job began
	Light    bool    `json:"light,omitempty"`    // may start beside others
	Shares   bool    `json:"shares,omitempty"`   // others may start beside it now
	Measured bool    `json:"measured,omitempty"` // long enough to know its cores
	Big      string  `json:"big,omitempty"`      // what it took too much of. Until 2026-12-26 also "it starts <tool>"
	Starts   string  `json:"starts,omitempty"`   // the build tool or browser it starts
	Beside   string  `json:"beside,omitempty"`   // the jobs that ran at the same time: project, class and key
	Again    bool    `json:"again,omitempty"`    // alone, because it failed beside others
	PeakMB   int64   `json:"peak_mb,omitempty"`
	Cores    float64 `json:"cores,omitempty"` // the most over some seconds
}

type State struct {
	Running []Job  `json:"running"` // more than one only when all are light
	Waiting []Job  `json:"waiting"`
	Outside []Job  `json:"outside"` // heavy jobs that did not ask for a turn
	Away    []Job  `json:"away"`    // on another machine
	Recent  []Job  `json:"recent"`
	Off     string `json:"sharing_off,omitempty"` // since when and why small jobs do not share
}

type Queue struct{ Lock string }

func Default() Queue {
	if p := os.Getenv("CHECK_HEAVY_LOCK"); p != "" {
		return Queue{p}
	}
	home, _ := os.UserHomeDir()
	return Queue{filepath.Join(home, ".cache/check/heavy.lock")}
}
func (q Queue) dir() string { return q.Lock + ".queue" }
func (q Queue) jobFile(pid int) string {
	return filepath.Join(q.dir(), "jobs", strconv.Itoa(pid)+".run")
}
func (q Queue) jobFiles() []string {
	files, _ := filepath.Glob(filepath.Join(q.dir(), "jobs", "*.run"))
	return files
}

type process struct {
	parent, group int
	started       int64
	name          string // of the program it runs now, at most 16 characters
}

// processes reads every process once, without starting one.
func processes() (map[int]process, error) {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	table := make(map[int]process, len(all))
	for i := range all {
		p := &all[i]
		if p.Proc.P_stat == 5 { // SZOMB: finished, only not collected yet
			continue
		}
		table[int(p.Proc.P_pid)] = process{int(p.Eproc.Ppid), int(p.Eproc.Pgid), p.Proc.P_starttime.Sec, unix.ByteSliceToString(p.Proc.P_comm[:])}
	}
	return table, nil
}
func under(table map[int]process, pid, ancestor int) bool {
	for range 64 {
		if pid == ancestor {
			return true
		}
		p, ok := table[pid]
		if !ok || pid <= 1 {
			return false
		}
		pid = p.parent
	}
	return false
}

// output runs a short system command; one that hangs must not hang the queue or the page.
func output(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

// startText is the text heavy.sh compares: `ps -o lstart` in this Mac's own time zone and plain
// English, whatever the caller's environment says.
func startText(started int64) string {
	zone, err := time.LoadLocation("Local")
	if link, e := os.Readlink("/etc/localtime"); e == nil {
		if _, name, ok := strings.Cut(link, "/zoneinfo/"); ok {
			if z, e := time.LoadLocation(name); e == nil {
				zone, err = z, nil
			}
		}
	}
	if err != nil {
		zone = time.Local
	}
	return strings.Join(strings.Fields(time.Unix(started, 0).In(zone).Format(time.ANSIC)), " ")
}

var clockText = regexp.MustCompile(`\b(\d\d):(\d\d):(\d\d)\b`)

// sameStart compares a ticket's start text with a process. The writer may have had another time
// zone or language, so only what those cannot change counts: zones differ by quarters of an hour.
func sameStart(text string, started int64) bool {
	if at, err := time.Parse("Mon Jan 2 15:04:05 2006", text); err == nil {
		d := at.Unix() - started
		return d%900 == 0 && max(d, -d) <= 26*3600
	}
	m := clockText.FindStringSubmatch(text)
	if m == nil {
		return text != "" // unknown writer: dropping a live place is worse
	}
	minute, _ := strconv.ParseInt(m[2], 10, 64)
	second, _ := strconv.ParseInt(m[3], 10, 64)
	return (minute*60+second-started)%900 == 0
}

type ticket struct {
	path string
	pid  int
}

// tickets lists live waiters in order. A ticket is dead when its process is gone or its PID was
// reused.
func (q Queue) tickets(table map[int]process, prune bool) []ticket {
	paths, _ := filepath.Glob(filepath.Join(q.dir(), "*.ticket"))
	sort.Strings(paths)
	live := []ticket{}
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		first, started, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
		pid, err := strconv.Atoi(first)
		p, ok := table[pid]
		if err == nil && ok && sameStart(started, p.started) {
			live = append(live, ticket{path, pid})
			continue
		}
		// The table may be older than the ticket, so ask the system before dropping it.
		if prune && (err != nil || !ok && syscall.Kill(pid, 0) == syscall.ESRCH || ok) {
			os.Remove(path)
		}
	}
	return live
}

// guarded runs fn while holding next.lock, as heavy.sh does to hand out numbers.
func (q Queue) guarded(fn func() error) error {
	if err := os.MkdirAll(filepath.Join(q.dir(), "jobs"), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(q.dir(), "next.lock"), os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return err
	}
	return fn()
}
func (q Queue) take(pid int) (path string, err error) {
	table, err := processes()
	if err != nil {
		return "", err
	}
	started := startText(table[pid].started)
	err = q.guarded(func() error {
		next := filepath.Join(q.dir(), "next")
		b, _ := os.ReadFile(next)
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		n++
		if e := os.WriteFile(next, fmt.Appendf(nil, "%d\n", n), 0644); e != nil {
			return e
		}
		path = filepath.Join(q.dir(), fmt.Sprintf("%010d.ticket", n))
		return replace(path, fmt.Appendf(nil, "%d %s\n", pid, started))
	})
	return path, err
}
func replace(path string, b []byte) error {
	if err := os.WriteFile(path+".new", b, 0644); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// Leave notes a job that runs on another machine, for the page. Return ends it.
func (q Queue) Leave(on, class, dir string, argv []string) Job {
	at := time.Now().Unix()
	j := Job{PID: os.Getpid(), Project: Project(dir), Class: class, Command: filepath.Base(argv[0]), Queued: at, Started: at, On: on}
	j.describeCommand(dir, argv)
	j.Content = content(Checkout(dir))
	q.guarded(func() error { q.save(j); return nil })
	return j
}

// Move notes where such a job runs now, or with an empty on, why it waits.
func (q Queue) Move(j *Job, on, why string) {
	j.On, j.Reason, j.Started = on, why, 0
	if on != "" {
		j.Started = time.Now().Unix()
	}
	q.save(*j)
}

// Return ends its record. why tells what stopped it from passing.
func (q Queue) Return(j Job, outcome string, exit int, why string) {
	j.Finished, j.Outcome, j.Exit, j.Reason = time.Now().Unix(), outcome, exit, why
	q.finish(j)
}

// away lists those jobs that run, and those that wait for a machine.
func (q Queue) away(table map[int]process) (run, wait []Job) {
	run, wait = []Job{}, []Job{}
	for _, f := range q.jobFiles() {
		j, ok := readJob(f)
		p := table[j.PID]
		switch {
		case !ok || j.On == "" && j.Image == "" || p.started == 0 || p.started > j.Queued+1:
		case j.On == "":
			wait = append(wait, j)
		default:
			run = append(run, j)
		}
	}
	return run, wait
}
func (q Queue) save(j Job) {
	b, _ := json.Marshal(j)
	replace(q.jobFile(j.PID), b)
}
func (q Queue) finish(j Job) {
	q.guarded(func() error {
		// Every job ever, for comparing weeks: some 10 MB a month. The line goes out in one write.
		if f, err := os.OpenFile(filepath.Join(q.dir(), "all-"+time.Now().Format("2006-01")+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
			line, _ := json.Marshal(j)
			f.Write(append(line, '\n'))
			f.Close()
		}
		jobs := append(q.history(), j)
		jobs = jobs[max(0, len(jobs)-historySize):]
		var b []byte
		for _, j := range jobs {
			line, _ := json.Marshal(j)
			b = append(append(b, line...), '\n')
		}
		// A runq that was killed outright leaves its job file behind. It still says what runs until
		// the holder ends.
		for _, f := range q.jobFiles() {
			j, _ := readJob(f)
			pid, _ := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".run"))
			if syscall.Kill(pid, 0) == syscall.ESRCH && (j.Holder == 0 || syscall.Kill(j.Holder, 0) == syscall.ESRCH) {
				os.Remove(f)
			}
		}
		return replace(filepath.Join(q.dir(), "history.jsonl"), b)
	})
	os.Remove(q.jobFile(j.PID)) // last, so that a job is always in one of the two: neighbours looks here first
}
func readJob(path string) (Job, bool) {
	var j Job
	b, err := os.ReadFile(path)
	return j, err == nil && json.Unmarshal(b, &j) == nil
}
func (q Queue) history() []Job {
	jobs := []Job{}
	f, err := os.Open(filepath.Join(q.dir(), "history.jsonl"))
	if err != nil {
		return jobs
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		var j Job
		if json.Unmarshal(s.Bytes(), &j) == nil {
			jobs = append(jobs, j)
		}
	}
	return jobs
}

// holder is the PID in the lock file if that process is alive and wrote it. It never touches the
// lock itself: a reader holding it for an instant would turn a real job away.
func (q Queue) holder(table map[int]process) int {
	fi, err := os.Stat(q.Lock)
	if err != nil {
		return 0
	}
	b, _ := os.ReadFile(q.Lock)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	p, ok := table[pid]
	if pid <= 1 || !ok || p.started > fi.ModTime().Unix()+1 {
		return 0
	}
	return pid
}

// Reader keeps what it learned about heavy.sh's jobs, which say nothing about themselves.
type Reader struct {
	Queue Queue
	seen  map[int]described
}
type described struct {
	started int64
	job     Job
}

func (r *Reader) Read() (State, error) {
	state := State{Running: []Job{}, Waiting: []Job{}, Outside: []Job{}, Away: []Job{}, Recent: []Job{}}
	table, err := processes()
	if err != nil {
		return state, err
	}
	seen := map[int]described{}
	describe := func(pid int) Job {
		if j, ok := readJob(r.Queue.jobFile(pid)); ok && j.PID == pid && j.Queued >= table[pid].started-1 {
			return j
		}
		d, ok := r.seen[pid]
		if !ok || d.started != table[pid].started {
			d = described{table[pid].started, Job{PID: pid, Project: Project(cwd(pid)), Command: name(pid)}}
		}
		seen[pid] = d
		return d.job
	}
	state.Running = append(state.Running, r.Queue.running(table)...)
	var elsewhere []Job
	state.Away, elsewhere = r.Queue.away(table)
	has := func(ok func(Job) bool) bool { return slices.ContainsFunc(state.Running, ok) }
	// The lock file names a job of heavy.sh, or one of those already listed.
	holder := r.Queue.holder(table)
	if has(func(j Job) bool { return j.Holder == holder || j.PID == holder }) {
		holder = 0
	}
	tickets, found := r.Queue.tickets(table, false), false
	for _, t := range tickets {
		if has(func(j Job) bool { return j.PID == t.pid }) {
			continue
		}
		j := describe(t.pid)
		if holder != 0 && !found && under(table, holder, t.pid) {
			if j.Started == 0 {
				j.Started = table[holder].started
				j.Command = name(holder)
			}
			state.Running, found = append(state.Running, j), true
			continue
		}
		if fi, e := os.Stat(t.path); e == nil && j.Queued == 0 {
			j.Queued = fi.ModTime().Unix()
		}
		j.Started = 0
		state.Waiting = append(state.Waiting, j)
	}
	if holder != 0 && !found { // a repo whose heavy.sh is older than the tickets
		j := describe(holder)
		if j.Started == 0 {
			j.Started = table[holder].started
		}
		state.Running = append(state.Running, j)
	}
	state.Waiting = append(state.Waiting, elsewhere...)
	others, err := outside(table, func(pid int) bool {
		return holder != 0 && (under(table, pid, holder) || under(table, holder, pid)) ||
			has(func(j Job) bool { return under(table, pid, j.Holder) }) ||
			slices.ContainsFunc(tickets, func(t ticket) bool { return under(table, t.pid, pid) })
	})
	if err != nil {
		return state, err
	}
	for _, l := range others {
		if slices.ContainsFunc(others, func(o loose) bool { return o.pid != l.pid && under(table, l.pid, o.pid) }) {
			continue // part of another one, as a compiler is of its build
		}
		j := describe(l.pid)
		j.Command, j.Started = l.what, table[l.pid].started
		if !slices.ContainsFunc(state.Outside, func(o Job) bool { return o.Project == j.Project && o.Command == j.Command }) {
			state.Outside = append(state.Outside, j)
		}
	}
	r.seen = seen
	state.Off = r.Queue.Off()
	state.Recent = r.Queue.history()
	state.Recent = state.Recent[max(0, len(state.Recent)-recentSize):]
	slices.Reverse(state.Recent)
	return state, nil
}
func cwd(pid int) string {
	out, _ := output("lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn")
	for line := range strings.SplitSeq(string(out), "\n") {
		if path, ok := strings.CutPrefix(line, "n"); ok {
			return path
		}
	}
	return ""
}
func name(pid int) string {
	out, _ := output("ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	return strings.TrimPrefix(filepath.Base(strings.TrimSpace(string(out))), "-")
}

// Checkout is the top folder of the repo or worktree dir is in, or dir itself.
func Checkout(dir string) string {
	for d := dir; d != "" && d != "/" && d != "."; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
	}
	return dir
}

// Project names the repo a folder is in; a worktree's .git file leads to its main repo.
func Project(dir string) string {
	if dir == "" {
		return "unknown"
	}
	top := Checkout(dir)
	if b, err := os.ReadFile(filepath.Join(top, ".git")); err == nil {
		main, _, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(string(b)), "gitdir: "), "/.git/worktrees/")
		if ok {
			return filepath.Base(main)
		}
	}
	return filepath.Base(top)
}
