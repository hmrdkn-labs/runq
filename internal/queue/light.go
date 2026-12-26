package queue

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A light job stays under these limits. They come from the whole test run of one project, the largest that
// should count: 2.0 GB and 1.1 cores. Its picture checks take 4.4 GB and 4.4 cores.
const (
	lightMemory = 2500 // MB, the job's whole family
	lightCores  = 2.5
	lightJobs   = 4 // at once
	lightRuns   = 3 // so many light runs, and others need not wait until it is measured
)

// fillers are programs that take every core, or whose short run says nothing about the next one: a
// build with nothing to do is small, and the same command can fill the Mac an hour later.
var fillers = regexp.MustCompile(`(?i)^(xcodebuild|swift.*|rustc|cargo.*|bazel.*|go|compile|link|clang.*|ninja|make|cmake|simctl|qemu.*)$`)

// pictures compares screenshots. A neighbour may change its timing, and so its pictures.
const pictures = "ui.mjs"

// verdict is what is known of a job before it starts.
type verdict struct {
	alone  string // why it cannot start beside another job, or ""
	closed bool   // and no job may start beside it either, however small it stays
	runs   int    // light ones that ended, of the last five
}

func (v verdict) known() bool { return v.runs >= lightRuns }

// judge decides by the command and its last five runs. A command that is new may start beside others:
// it is measured while it runs, and nobody joins it until it has stayed light for a while.
func judge(j Job, argv []string, history []Job) verdict {
	v := verdict{}
	for word := range words(argv) {
		if word == pictures {
			return verdict{alone: "it compares pictures", closed: true}
		}
		if v.alone == "" && fillers.MatchString(word) {
			v.alone = "it names " + word
		}
	}
	finished, seen := false, 0
	for _, old := range slices.Backward(history) {
		if old.Key != j.Key || old.Started == 0 || old.On != "" {
			continue
		}
		if size := old.large(); size != "" {
			return verdict{alone: "its last runs were large: " + size, closed: true}
		}
		if tool := old.tool(); v.alone == "" && fillers.MatchString(tool) {
			v.alone = "it starts " + tool
		}
		finished = finished || old.Outcome == "finished"
		if old.Outcome == "finished" || old.Outcome == "failed" {
			v.runs++
		}
		if seen++; seen == 5 {
			break
		}
	}
	if !finished {
		v.runs = 0
	}
	return v
}

// large says what a job took too much of, or "".
func (j Job) large() string {
	switch {
	case j.Big != "" && !strings.HasPrefix(j.Big, oldTool):
		return j.Big
	case j.PeakMB > lightMemory:
		return fmt.Sprintf("%.1f GB of memory", float64(j.PeakMB)/1000)
	case j.Cores > lightCores:
		return fmt.Sprintf("%.1f cores", j.Cores)
	}
	return ""
}

const oldTool = "it starts " // how Big named a tool until 2026-12-26

func (j Job) tool() string {
	if name, ok := strings.CutPrefix(j.Big, oldTool); ok {
		return name
	}
	return j.Starts
}

// words are the names of programs and files in a command, also inside a script for a shell.
func words(argv []string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, a := range argv {
			for _, word := range strings.FieldsFunc(a, func(r rune) bool { return strings.ContainsRune(" \t\n;|&()<>\"'`=$", r) }) {
				if !yield(filepath.Base(word)) {
					return
				}
			}
		}
	}
}

// alone is the rule of before 2026-12-26, for when sharing is off. It says why this job must have the
// Mac to itself, or "" when it is light. Before its first run only a plain test runner counts as light.
func alone(j Job, argv []string, history []Job) string {
	if j.Class == "browser" {
		return "browser checks run alone"
	}
	for word := range words(argv) {
		if fillers.MatchString(word) {
			return "it names " + word
		}
	}
	known, seen := false, 0
	for _, old := range slices.Backward(history) {
		if old.Key != j.Key || old.Started == 0 || old.On != "" {
			continue
		}
		if size := old.large(); size != "" {
			return "its last runs were large: " + size
		}
		if tool := old.tool(); tool != "" {
			return "it starts " + tool
		}
		known = known || old.Outcome == "finished"
		if seen++; seen == 5 {
			break
		}
	}
	if known || plainTests(argv) {
		return ""
	}
	return "its size is not known yet"
}

func (q Queue) switchFile() string { return filepath.Join(q.dir(), "sharing-off") }

// Off says why sharing is off, or "" while it is on.
func (q Queue) Off() string {
	b, err := os.ReadFile(q.switchFile())
	if err != nil {
		return ""
	}
	return cmp.Or(strings.TrimSpace(string(b)), "no reason given")
}

// byItself ends the reason when runq turned sharing off, not a person.
const byItself = ": macOS reported that memory is short"

// TellOff calls say once with the reason after runq turned sharing off by itself.
func (q Queue) TellOff(say func(why string) error) error {
	why, told := q.Off(), q.switchFile()+".told"
	if b, _ := os.ReadFile(told); !strings.HasSuffix(why, byItself) || string(b) == why {
		return nil
	}
	if err := say(why); err != nil {
		return err
	}
	return replace(told, []byte(why))
}

// Share turns sharing on with an empty why, else off. Every waiter looks before it starts.
func (q Queue) Share(why string) error {
	if why != "" {
		return q.guarded(func() error { return replace(q.switchFile(), []byte(why+"\n")) })
	}
	if err := os.Remove(q.switchFile()); !os.IsNotExist(err) {
		return err
	}
	return nil
}

// neighbours names the jobs that had this Mac at the same time as j, which ends now.
func (q Queue) neighbours(j Job) string {
	table, err := processes()
	if err != nil {
		return ""
	}
	names, seen, now := []string{}, map[int]bool{j.Holder: true}, time.Now().Unix()
	add := func(o Job, end int64) {
		// Times are whole seconds: a job that ended in the second in which this one began came before it.
		if o.On == "" && o.Holder > 1 && !seen[o.Holder] && o.Started > 0 && o.Started < max(now, j.Started+1) && end > j.Started {
			seen[o.Holder] = true
			names = append(names, strings.TrimSpace(o.Project+" "+o.Class)+" "+o.Key)
		}
	}
	for _, f := range q.jobFiles() {
		// Its command may have ended while its runq still writes the record.
		if o, ok := readJob(f); ok && (table[o.PID].started > 0 && table[o.PID].started <= o.Queued+1 || table[o.Holder].started > 0 && table[o.Holder].started <= o.Started+1) {
			add(o, now+1)
		}
	}
	for _, o := range q.history() {
		add(o, o.Finished)
	}
	return strings.Join(names, ", ")
}

func plainTests(argv []string) bool {
	command := strings.Join(argv, " ")
	if len(argv) > 2 && shell.MatchString(filepath.Base(argv[0])) && argv[1] == "-c" {
		command = redirect.ReplaceAllString(strings.TrimPrefix(argv[2], "exec "), "")
	}
	return plain.MatchString(command) && !strings.ContainsAny(command, ";|&\n") &&
		!strings.Contains(command, "--parallel") && !strings.Contains(command, "playwright")
}

// plain is a test runner of JavaScript or Python itself, not a package script that may do anything.
var plain = regexp.MustCompile(`^(\S*/)?((bun( --bun)?|deno) test|(node|bun( --bun)?|bunx) (\S*/)?(vitest|jest|mocha)(\.m?js)?|vitest|jest|mocha|pytest|python[\d.]* -m pytest)( |$)`)

var (
	redirect  = regexp.MustCompile(`\s*\d?>>?\s*("[^"]*"|\S+)`)
	temporary = regexp.MustCompile(`(/private)?(/tmp|/var/folders)/[^\s"']+`)
	variable  = regexp.MustCompile(`^\w+=`) // before the program, as env takes them
	script    = regexp.MustCompile(`\.(sh|bash|py|rb|[cm]?[jt]sx?)$`)
)

func hash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// describeCommand gives the same key to one command in every checkout and temporary folder, and
// keeps no argument readable.
func (j *Job) describeCommand(dir string, argv []string) {
	top := Checkout(dir)
	j.Checkout = hash(top)
	inside, _ := filepath.Rel(top, dir) // two packages of one repo may have scripts of one name
	words, program := make([]string, len(argv)), false
	for i, a := range argv {
		words[i] = strings.ReplaceAll(a, top, ".")
		// A temporary log has another name every time. A script there is the program itself.
		first := i > 0 && !program && !strings.HasPrefix(a, "-") && !variable.MatchString(a)
		if program = program || first; i > 0 && !first && !script.MatchString(a) {
			words[i] = temporary.ReplaceAllString(words[i], "T")
		}
	}
	j.Key = hash(append([]string{j.Project, j.Class, inside}, words...)...)
}

// running lists runq's jobs that have the lock now. One whose runq was killed still counts, for as
// long as its holder lives.
func (q Queue) running(table map[int]process) []Job {
	jobs := []Job{}
	for _, f := range q.jobFiles() {
		j, ok := readJob(f)
		p, alive := table[j.Holder]
		// Without a holder it is not in the lock: a job on another machine, or an older runq's.
		if ok && j.Started > 0 && j.Holder > 1 && alive && p.started <= j.Started+1 {
			jobs = append(jobs, j)
		}
	}
	slices.SortFunc(jobs, func(a, b Job) int { return int(a.Started - b.Started) })
	return jobs
}

// A job that always ended within moment may pass those that wait before it, but each of them is
// passed at most mostPassed times, so a large job loses a minute or two and not its turn.
const (
	moment     = 30 // seconds
	mostPassed = 3
)

// quick is true when the last runs of a command here, three or more, all took a moment.
func quick(key string, history []Job) bool {
	seen := 0
	for _, j := range slices.Backward(history) {
		if j.Key != key || j.Started == 0 || j.On != "" || j.Outcome != "finished" && j.Outcome != "failed" {
			continue
		}
		if j.Finished-j.Started > moment {
			return false
		}
		if seen++; seen == 10 {
			break
		}
	}
	return seen >= 3
}

// next says whose turn it is: the first quick job if it may pass all before it, else the first job.
// Every waiter works this out for itself, so all must come to the same answer.
func (q Queue) next(waiting []ticket, history, running []Job) int {
	for i, t := range waiting {
		w, ok := readJob(q.jobFile(t.pid))
		if !ok || w.PID != t.pid { // a job of heavy.sh
			fi, err := os.Stat(t.path)
			if err != nil {
				return 0
			}
			w = Job{Queued: fi.ModTime().Unix()}
		}
		if w.Key != "" && quick(w.Key, history) {
			return i
		}
		passed := 0
		for _, o := range slices.Concat(history, running) {
			if o.On == "" && o.Started > 0 && o.Queued > w.Queued {
				passed++
			}
		}
		if passed >= mostPassed {
			return 0
		}
	}
	return 0
}

// Longest is how long this command took here at most in its last runs, or 0.
func (q Queue) Longest(class, dir string, argv []string) time.Duration {
	j := Job{Project: Project(dir), Class: class}
	j.describeCommand(dir, argv)
	longest := int64(0)
	for _, old := range q.history() {
		if old.Key == j.Key && old.Started > 0 && old.On == "" {
			longest = max(longest, old.Finished-old.Started)
		}
	}
	return time.Duration(longest) * time.Second
}

// Free tells whether a large job could start here now: none runs or waits, and there is room. A job
// inside another one already has this Mac, and must not make it wait.
func (q Queue) Free(blocked func(skip func(pid int) bool, beside bool) (string, error)) bool {
	table, err := processes()
	if err != nil {
		return false
	}
	if outer, _ := strconv.Atoi(os.Getenv(heldBy)); outer > 1 && under(table, os.Getpid(), outer) {
		return true
	}
	if len(q.tickets(table, false)) > 0 {
		return false
	}
	lock, err := q.lock(false)
	if err != nil {
		return false
	}
	lock.Close()
	reason, err := blocked(func(int) bool { return false }, false)
	return err == nil && reason == ""
}

// OthersWait is true while a job of another project waits for a place on a server.
func (q Queue) OthersWait(project string) bool {
	table, err := processes()
	if err != nil {
		return false
	}
	_, wait := q.away(table)
	return slices.ContainsFunc(wait, func(j Job) bool { return j.Project != project })
}

// beside says why a job that may share cannot start next to the running ones.
func beside(j Job, running []Job, table map[int]process, off bool) string {
	for _, r := range running {
		switch {
		case off && (!r.Light || r.Starts != ""):
			return "a heavy job is running"
		case r.Big != "":
			return "a job that runs now is larger than expected"
		case !r.Shares && r.Light:
			return "a job has just started; measuring it first"
		case !r.Shares:
			return "a heavy job is running"
		case r.Checkout == j.Checkout:
			return "another job of this checkout is running"
		case r.Key == j.Key && !off:
			// Both may use one fixed port, and the second would test the first one's server.
			return "the same command runs in another checkout"
		case table[r.PID].started == 0:
			return "a job whose runq was killed still runs, and nothing measures it"
		}
	}
	if len(running) >= lightJobs {
		return fmt.Sprintf("%d small jobs are running", len(running))
	}
	return ""
}

// usage follows how much of the Mac a job's family takes.
type usage struct {
	window   time.Duration // to average cores over: a short burst does not make a job big
	peak     int64         // MB
	cores    float64
	big      string
	starts   string        // the build tool or browser among its programs
	measured bool          // over one whole window
	settle   time.Duration // to stay light before others may join
	settled  bool
	began    time.Time
	looked   time.Time
	at       time.Time
	cpu      map[int]float64
}

// look is called often. The names are read again each time, because a process that starts as a shell
// may become a compiler.
func (u *usage) look(members map[int]int64, table map[int]process) {
	for pid := range members {
		// A build tool says more about the next run than a browser.
		if name := table[pid].name; !fillers.MatchString(u.starts) && (fillers.MatchString(name) || u.starts == "" && browser.MatchString(name)) {
			u.starts = name
		}
	}
	if u.began.IsZero() {
		u.began = time.Now()
	}
	if time.Since(u.looked) >= u.window/4 {
		u.looked = time.Now()
		u.measure(members)
	}
	u.settled = u.settled || u.measured && time.Since(u.began) >= u.settle
}
func (u *usage) mark(why string) {
	if u.big == "" {
		u.big = why
	}
}
func (u *usage) measure(members map[int]int64) {
	if len(members) == 0 {
		return
	}
	pids := make([]string, 0, len(members))
	for pid := range members {
		pids = append(pids, strconv.Itoa(pid))
	}
	out, _ := output("ps", "-o", "pid=,rss=,time=", "-p", strings.Join(pids, ",")) // exits 1 when one has just ended
	memory, used, cpu := int64(0), 0.0, map[int]float64{}
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		kb, _ := strconv.ParseInt(f[1], 10, 64)
		memory += kb
		cpu[pid] = seconds(f[2])
		used += max(0, cpu[pid]-u.cpu[pid])
	}
	u.peak = max(u.peak, memory>>10)
	if u.peak > lightMemory {
		u.mark(fmt.Sprintf("%.1f GB of memory", float64(u.peak)/1000))
	}
	if passed := time.Since(u.at); u.at.IsZero() {
		u.at, u.cpu = time.Now(), cpu
	} else if passed >= u.window {
		u.measured = true
		u.cores = max(u.cores, used/passed.Seconds())
		u.at, u.cpu = time.Now(), cpu
		if u.cores > lightCores {
			u.mark(fmt.Sprintf("%.1f cores", u.cores))
		}
	}
}

// seconds reads ps's processor time, "[hours:]minutes:seconds".
func seconds(text string) float64 {
	total := 0.0
	for part := range strings.SplitSeq(text, ":") {
		n, _ := strconv.ParseFloat(part, 64)
		total = total*60 + n
	}
	return total
}

// lock takes the Mac: shared for a light job, so that other light ones may join, else exclusive.
// lockf, which heavy.sh uses, is always exclusive, so it waits for both and both wait for it.
func (q Queue) lock(light bool) (*os.File, error) {
	f, err := os.OpenFile(q.Lock, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if light {
		how = syscall.LOCK_SH
	}
	if err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errTaken
	}
	return f, nil
}

var errTaken = errors.New("a heavy job is running")
