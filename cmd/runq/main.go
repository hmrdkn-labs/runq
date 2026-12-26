// runq gives heavy jobs their turn on this Mac, in the order they were asked for.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hmrdkn-labs/runq/internal/away"
	"github.com/hmrdkn-labs/runq/internal/away/server"
	"github.com/hmrdkn-labs/runq/internal/hub"
	"github.com/hmrdkn-labs/runq/internal/hub/mac"
	"github.com/hmrdkn-labs/runq/internal/queue"
)

const usage = `runq gives heavy jobs their turn on this Mac, first come, first served: large jobs alone, small
ones side by side.

  runq run [--class build|test|browser|install] [--limit 2h] [--wait 0] -- <command> [arguments]
  runq run --image current [--bring <folder>] ... -- <command>    in a VM on a server, never here
  runq status [--json]
  runq share [on | off [reason]]    small jobs side by side, or by the rules of before 2026-12-26

  runq send [--limit 30m] [--class test] [--bring <folder>] ... -- <command>    the same without this Mac: it may sleep
  runq wait <id> | log <id> | cancel <id>
  runq jobs [--json]

It waits while another heavy job runs, or while memory, disk or processor is short, and says why.
A job is small while it stays under 2.5 GB and 2.5 cores. Others start beside it once it has been small
for 30 seconds, or at once when its last three runs were, but only with 40% of memory free and a load
under the core count, at most four together and one per checkout. A build starts alone. Picture checks
(ui.mjs), commands that were large lately and jobs that read their input from a pipe stay alone.
A test or browser job that fails beside others runs once more, alone. If it passes then, a line says
"passed at the second try"; when runq could not read what it printed first, because that went through a
pipe, the failure stands. Builds and installs are never started again.
A build tool, a test browser or a large test program started without runq counts as a heavy job.
It returns the command's exit code; 124 means a time limit was reached.
--class browser also closes browsers the command left open.
--image runs it in a throwaway Linux VM without network, with this folder's tracked and new files and
its packages for Linux, and CHECK_ROOT set. "current" is the newest image; its exact id is recorded and
in CHECK_IMAGE, and an older id works too, for a project whose pictures belong to it. It waits while no server is free. --bring names a folder
in this one whose files come back when the command wrote them, also when it fails.
send hands such a job to homelab and prints its id. homelab gives it to the workstation when that has
a place, and else runs it itself, 3 to 5 times slower: 124 there means "not finished on homelab". wait
prints its output, brings its files back and returns its exit code, however often the connection is
lost. log shows the output so far. Sent from a T3 thread, that thread gets
one line when the job has ended, so an agent may end its turn after send.
RUNQ_SERVER=workstation or homelab uses only that one; RUNQ_HERE=1 keeps tests on this Mac.
--limit is the longest the command may run (with --image, 30m unless given). --wait is the longest to wait for a turn; 0 is no limit.
`

// While waiting, arguments travel in the environment: a waiting "xcodebuild" in the process list
// would look like a running one to every other waiter, and all of them would wait forever.
const hidden = "RUNQ_ARGUMENTS"

func main() {
	args := os.Args[1:]
	if len(args) > 2 && args[0] == queue.HoldArg {
		os.Exit(queue.Hold(args[1:]))
	}
	if raw, ok := os.LookupEnv(hidden); ok && len(args) == 1 && args[0] == "job" {
		os.Unsetenv(hidden)
		args = nil
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			fail("%v", err)
		}
		os.Exit(run(args))
	}
	switch {
	case len(args) > 0 && args[0] == "run":
		parse(args[1:]) // report a wrong flag before hiding the arguments
		self, err := os.Executable()
		if err != nil {
			fail("%v", err)
		}
		b, _ := json.Marshal(args[1:])
		fail("%v", syscall.Exec(self, []string{"runq", "job"}, append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, hidden+"=") }), hidden+"="+string(b))))
	case len(args) > 0 && args[0] == "status":
		status(len(args) > 1 && args[1] == "--json")
	case len(args) > 0 && args[0] == "share":
		share(args[1:])
	case len(args) > 0 && args[0] == "send":
		os.Exit(send(args[1:]))
	case len(args) == 2 && (args[0] == "wait" || args[0] == "log" || args[0] == "cancel"):
		os.Exit(sent(args[0], args[1]))
	case len(args) > 0 && args[0] == "jobs":
		os.Exit(jobs(len(args) > 1 && args[1] == "--json"))
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}
func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "runq: "+format+"\n", a...)
	os.Exit(2)
}

// inImage is what --image adds.
type inImage struct {
	id    string
	bring []string
}

func parse(args []string) ([]string, queue.Options, inImage) {
	var vm inImage
	o := queue.Options{Poll: 2 * time.Second, Grace: 5 * time.Second, Window: 8 * time.Second, Settle: 30 * time.Second,
		Blocked: queue.Room, Strained: queue.Strained, Cases: away.Cases, Log: os.Stderr}
	f := flag.NewFlagSet("runq run", flag.ExitOnError)
	f.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	f.StringVar(&o.Class, "class", "build", "")
	f.DurationVar(&o.Limit, "limit", 2*time.Hour, "")
	f.DurationVar(&o.QueueLimit, "wait", 0, "")
	f.StringVar(&vm.id, "image", "", "")
	f.Func("bring", "", func(folder string) error { vm.bring = append(vm.bring, folder); return nil })
	f.Parse(args)
	limited := false
	f.Visit(func(g *flag.Flag) { limited = limited || g.Name == "limit" })
	if vm.id != "" && !limited {
		o.Limit = 30 * time.Minute
	}
	if vm.id == "" && len(vm.bring) > 0 {
		fail("--bring needs --image")
	}
	if !slices.Contains([]string{"build", "test", "browser", "install"}, o.Class) {
		fail("unknown class %q", o.Class)
	}
	if o.Limit <= 0 || o.QueueLimit < 0 {
		fail("--limit must be above 0, and --wait 0 or more")
	}
	if f.NArg() == 0 {
		fail("no command to run")
	}
	return f.Args(), o, vm
}
func run(args []string) int {
	argv, o, vm := parse(args)
	if name := os.Getenv("RUNQ_SERVER"); name != "" {
		if err := away.Only(name); err != nil {
			fail("%v", err)
		}
	}
	if vm.id != "" {
		return inVM(argv, o, vm)
	}
	var there away.Result
	if o.Class == "test" {
		there = elsewhere(argv, o.Limit)
	}
	return settle(there, argv, func(argv []string) int {
		if dir, err := os.Getwd(); err == nil {
			advise(dir, argv, o.Class)
		}
		return queue.Default().Run(argv, o)
	}, os.Stderr)
}

// settle makes one result of what the tests did there and, where that is not enough, do here.
func settle(there away.Result, argv []string, here func([]string) int, say io.Writer) int {
	switch {
	case there.Passed:
		return 0
	case len(there.Cases) > 0:
		return 1
	}
	// The files that failed there may only confirm that. If they pass here, all tests run.
	if there.Again != nil {
		if code := here(there.Again); code != 0 {
			return code
		}
		fmt.Fprintln(say, "runq: those files pass here, so now all tests run")
	}
	code := here(argv)
	if code == 0 && there.Failed { // whoever saves passes must not save this one
		if len(there.Tests) == 0 {
			there.Tests = []string{"(it named no test)"}
		}
		for _, name := range there.Tests {
			fmt.Fprintf(say, "runq: passed at the second try: %s\n", name)
		}
	}
	return code
}

// advise names the way to a server for a job that this Mac would better not do. runq does not send
// it by itself: a script may write files that would not come back, and nothing would say so.
func advise(dir string, argv []string, class string) {
	name, long := queue.Project(dir), queue.Default().Longest(class, dir, argv)
	switch {
	case loose(dir, argv):
		if s, err := (&queue.Reader{Queue: queue.Default()}).Read(); err == nil && len(s.Running)+len(s.Waiting) > 0 {
			fmt.Fprintln(os.Stderr, "runq: this waits because its script is in no checkout. In one, a server can take it now: runq run --image current -- <command>")
		}
	case long < 10*time.Minute:
	case away.Cleared(name):
		fmt.Fprintf(os.Stderr, "runq: this took %s here before. A server can take it: runq run --image current [--bring <folder it writes>] -- <command>\n", long.Round(time.Minute))
	default:
		fmt.Fprintf(os.Stderr, "runq: this took %s here before. No server may take it: %s has not been checked for that\n", long.Round(time.Minute), name)
	}
}

// loose is true for a script in a temporary folder, or one that runs outside any checkout. Agents
// write such scripts, and runq cannot tell what they need, so they cannot be sent.
func loose(dir string, argv []string) bool {
	if !slices.Contains([]string{"bun", "node", "bash", "sh", "python3"}, filepath.Base(argv[0])) {
		return false
	}
	if _, err := os.Stat(filepath.Join(queue.Checkout(dir), ".git")); err != nil {
		return true
	}
	for _, w := range argv[1:] {
		if strings.HasPrefix(w, "--") {
			continue
		}
		return slices.ContainsFunc([]string{"/tmp/", "/private/tmp/", "/var/folders/", "/private/var/folders/"}, func(p string) bool { return strings.HasPrefix(w, p) })
	}
	return false
}

// inVM runs a job that asks for an image. It takes no turn here, because it never runs here.
func inVM(argv []string, o queue.Options, vm inImage) int {
	dir, err := os.Getwd()
	if err != nil {
		fail("%v", err)
	}
	job := away.Job{Project: queue.Project(dir), Image: vm.id, Root: dir, Argv: argv, Bring: vm.bring, Memory: 4000, Limit: o.Limit}
	if o.Class == "browser" {
		job.Memory = 6000
	}
	if err = job.Check(); err != nil {
		fail("%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals, stopped := make(chan os.Signal, 1), make(chan int, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() { stopped <- 128 + int((<-signals).(syscall.Signal)); cancel() }()

	q := queue.Default()
	note := q.Leave("", o.Class, dir, argv)
	note.Image = job.Image
	since, said := time.Now(), false
	code, err := job.InImage(ctx, 15*time.Second, func(on, why string) {
		q.Move(&note, on, why)
		if on != "" {
			return
		}
		if !said {
			fmt.Fprintf(os.Stderr, "runq: waiting: %s\n", why)
			said = true
		}
		if o.QueueLimit > 0 && time.Since(since) > o.QueueLimit {
			stopped <- 124
			cancel()
		}
	}, os.Stdout, os.Stderr)
	outcome := "finished"
	switch {
	case ctx.Err() != nil:
		if code = <-stopped; code == 124 {
			fmt.Fprintf(os.Stderr, "runq: gave up after waiting %s\n", o.QueueLimit)
			outcome = "gave up waiting"
		} else {
			outcome = "cancelled"
		}
	case err == server.ErrLimit:
		fmt.Fprintf(os.Stderr, "runq: stopped after %s, the limit for one job\n", o.Limit)
		code, outcome = 124, "timed out"
	case err != nil:
		fmt.Fprintf(os.Stderr, "runq: %v\n", err)
		code, outcome = 125, "not done there"
	case code != 0:
		outcome = "failed"
	}
	why := ""
	if err != nil && ctx.Err() == nil {
		why = err.Error()
	}
	q.Return(note, outcome, code, why)
	return code
}

// send hands a job to the hub on homelab. Only its id goes to the output.
func send(args []string) int {
	job, class := away.Job{Image: away.Current, Memory: 4000}, "test"
	f := flag.NewFlagSet("runq send", flag.ExitOnError)
	f.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	f.StringVar(&class, "class", class, "")
	f.DurationVar(&job.Limit, "limit", 30*time.Minute, "")
	f.Func("bring", "", func(folder string) error { job.Bring = append(job.Bring, folder); return nil })
	f.Parse(args)
	dir, err := os.Getwd()
	switch {
	case err != nil:
		fail("%v", err)
	case !slices.Contains([]string{"build", "test", "browser", "install"}, class):
		fail("unknown class %q", class)
	case job.Limit < time.Second:
		fail("--limit must be a second or more")
	case f.NArg() == 0:
		fail("no command to run")
	}
	if class == "browser" {
		job.Memory = 6000
	}
	job.Project, job.Root, job.Argv = queue.Project(dir), dir, f.Args()
	if err = job.Check(); err != nil {
		fail("%v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	id, err := mac.Send(ctx, job, class)
	if id != "" {
		fmt.Println(id)
	}
	return ended(ctx, err)
}

// ended is the exit code for a question to the hub, and says what went wrong.
func ended(ctx context.Context, err error) int {
	switch {
	case ctx.Err() != nil:
		return 130
	case err == nil:
		return 0
	}
	fmt.Fprintf(os.Stderr, "runq: %v\n", err)
	if errors.As(err, new(mac.Refusal)) {
		return 2
	}
	return 125
}

// sent asks about one job on the hub.
func sent(verb, id string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if verb == "cancel" {
		return ended(ctx, mac.Cancel(ctx, id))
	}
	ask := mac.Wait
	if verb == "log" {
		ask = mac.Log
	}
	j, err := ask(ctx, id, os.Stdout, os.Stderr)
	if code := ended(ctx, err); code != 0 {
		return code
	}
	switch {
	case j.Started == 0 && j.Ended == 0:
		fmt.Fprintf(os.Stderr, "runq: it waits on %s%s\n", j.Server, because(j))
	case j.Ended == 0:
		fmt.Fprintf(os.Stderr, "runq: it still runs on %s\n", j.Server)
	case j.Outcome != "finished" && j.Outcome != "failed":
		fmt.Fprintf(os.Stderr, "runq: %s%s\n", j.Outcome, because(j))
	}
	if verb == "log" {
		return 0
	}
	return j.Exit
}
func because(j hub.Job) string {
	if j.Why == "" {
		return ""
	}
	return ": " + j.Why
}
func jobs(asJSON bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	s, err := mac.Jobs(ctx)
	if err != nil {
		return ended(ctx, err)
	}
	if asJSON {
		json.NewEncoder(os.Stdout).Encode(s)
		return 0
	}
	for _, j := range s.Running {
		fmt.Printf("%s  running %s: %s, %s\n", j.ID, time.Since(time.Unix(j.Started, 0)).Round(time.Second), j.Repo, j.Command)
	}
	for _, j := range s.Waiting {
		fmt.Printf("%s  waiting %s: %s, %s%s\n", j.ID, time.Since(time.Unix(j.Queued, 0)).Round(time.Second), j.Repo, j.Command, because(j))
	}
	for _, j := range s.Recent {
		fmt.Printf("%s  %s (%d): %s, %s, at %s\n", j.ID, j.Outcome, j.Exit, j.Repo, j.Command, time.Unix(j.Ended, 0).Format("01-02 15:04"))
	}
	return 0
}

// elsewhere lets the workstation run these tests when it can, and says what came of it.
func elsewhere(argv []string, limit time.Duration) (r away.Result) {
	dir, err := os.Getwd()
	if err != nil || os.Getenv("RUNQ_HERE") != "" {
		return r
	}
	top := queue.Checkout(dir)
	tests, ok := away.Can(queue.Project(dir), top, argv)
	if !ok {
		return r
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	q := queue.Default()
	job := q.Leave(away.Host(), "test", dir, argv)
	job.Image = away.Current // in the record, and so that others see it wait
	q.Move(&job, away.Host(), "")
	r = away.Run(ctx, queue.Project(dir), top, dir, tests, limit, func(on, why string) { q.Move(&job, on, why) }, func() bool { return q.Free(queue.Room) }, os.Stdout, os.Stderr)
	switch {
	case r.Passed:
		q.Return(job, "finished", 0, "")
		for _, name := range r.Slow {
			fmt.Fprintf(os.Stderr, "runq: took over 5 s there, more than Bun allows by itself: %s\n", name)
		}
		fmt.Fprintf(os.Stderr, "runq: passed on the %s\n", r.On)
		return r
	case ctx.Err() == context.Canceled:
		q.Return(job, "cancelled", 130, "")
		os.Exit(130)
	case r.Failed:
		q.Return(job, "failed", 1, "")
	case r.Sent:
		q.Return(job, "not done there", 0, r.Why)
	default:
		q.Return(job, "not sent", 0, r.Why)
	}
	for _, name := range r.Tests {
		fmt.Fprintf(os.Stderr, "runq: failed there: %s\n", name)
	}
	if f := keep(r.Output); f != "" {
		fmt.Fprintf(os.Stderr, "runq: its whole output there: %s\n", f)
	}
	if len(r.Cases) > 0 {
		for _, c := range r.Cases {
			fmt.Fprintf(os.Stderr, "runq: a random test found a case that breaks it: %s\n", c)
		}
		fmt.Fprintf(os.Stderr, "runq: failed on the %s. It does not run again, because other cases would prove nothing. The seed and path repeat this one\n", away.Host())
		return r
	}
	what := "Running it here"
	if r.Again != nil {
		what = "The files that failed run here first"
	}
	fmt.Fprintf(os.Stderr, "runq: not on the %s: %s. %s.\n", away.Host(), r.Why, what)
	return r
}

// keep stores the output of a run that failed on a server, and only the last 20 of them.
func keep(output []byte) string {
	home, err := os.UserHomeDir()
	if err != nil || len(output) == 0 {
		return ""
	}
	dir := filepath.Join(home, ".cache/check/failed-there")
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, fmt.Sprintf("%s-%d.log", time.Now().Format("20060102-150405"), os.Getpid()))
	if os.WriteFile(path, output, 0600) != nil {
		return ""
	}
	old, _ := filepath.Glob(filepath.Join(dir, "*.log")) // sorted, so by age
	for _, f := range old[:max(0, len(old)-20)] {
		os.Remove(f)
	}
	return path
}

// share shows or turns the switch for small jobs side by side.
func share(args []string) {
	q := queue.Default()
	var err error
	switch {
	case len(args) == 0:
	case args[0] == "on" && len(args) == 1:
		err = q.Share("")
	case args[0] == "off":
		err = q.Share(time.Now().Format("2006-01-02 15:04") + ": " + cmp.Or(strings.Join(args[1:], " "), "turned off by hand"))
	default:
		fail("runq share [on | off [reason]]")
	}
	if err != nil {
		fail("%v", err)
	}
	if why := q.Off(); why != "" {
		fmt.Println("Sharing is off since " + why)
	} else {
		fmt.Println("Sharing is on")
	}
}

func status(asJSON bool) {
	r := queue.Reader{Queue: queue.Default()}
	s, err := r.Read()
	if err != nil {
		fail("%v", err)
	}
	if asJSON {
		json.NewEncoder(os.Stdout).Encode(s)
		return
	}
	since := func(at int64) time.Duration { return time.Since(time.Unix(at, 0)).Round(time.Second) }
	label := func(j queue.Job) string {
		return strings.Join(slices.DeleteFunc([]string{j.Project, j.Class, j.Command}, func(s string) bool { return s == "" }), ", ")
	}
	if why := r.Queue.Off(); why != "" {
		fmt.Println("Sharing is off since " + why)
	}
	if len(s.Running) == 0 {
		fmt.Println("Running: nothing")
	}
	for _, j := range s.Running {
		fmt.Printf("Running: %s, for %s\n", label(j), since(j.Started))
	}
	for _, j := range s.Away {
		fmt.Printf("On the %s: %s, for %s\n", j.On, label(j), since(j.Started))
	}
	for _, j := range s.Outside {
		fmt.Printf("Outside the queue: %s, for %s\n", label(j), since(j.Started))
	}
	for i, j := range s.Waiting {
		fmt.Printf("%7d. %s, waiting %s", i+1, label(j), since(j.Queued))
		if j.Reason != "" {
			fmt.Printf(" (%s)", j.Reason)
		}
		fmt.Println()
	}
}
