// Package away runs a project's tests in a throwaway VM on the workstation instead of on this Mac. It never decides
// more than "passed": anything else is left to the Mac, so a slow or unreachable PC cannot fail a test.
// A job that asks for an image is different: it runs only there, and its result counts.
package away

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hmrdkn-labs/runq/internal/away/server"
	"github.com/hmrdkn-labs/runq/internal/queue"
)

var servers = []server.Server{server.Workstation, server.Homelab}

// Host is where plain tests go. homelab is so slow that tests there pass their time limits.
func Host() string { return servers[0].Name }

// Only makes jobs use one server, by name, to compare the two.
func Only(name string) error {
	i := slices.IndexFunc(servers, func(s server.Server) bool { return s.Name == name })
	if i < 0 {
		return fmt.Errorf("there is no server %q", name)
	}
	servers = servers[i : i+1]
	return nil
}

// project is what may leave this Mac for one project. Before adding one, make sure that it holds no
// secret and no real person's data, committed or not, but in its private files.
type project struct {
	private []string          // files that never leave, in every branch; its runq.private may add more
	folders map[string]string // variables that name another project's checkout, which goes along
	env     []string          // variables that are passed on
	tests   bool              // its tests go by themselves
	scripts []string          // also these, which only test: they leave no file that matters
	since   string            // they go only from a checkout that contains this commit
	limit   time.Duration     // the longest they may take there, when not 20 minutes
	long    bool              // its jobs always leave one place of a server free
}

var projects = map[string]project{
	"shop":   {tests: true},
	"chat":   {tests: true},
	"checks": {},
	// A project with everything: one private file, a second checkout that goes along, a script that only
	// tests, and tests that take long and fail at random before the commit below.
	"library": {
		tests: true, since: "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567", limit: 90 * time.Minute, long: true,
		private: []string{"PRIVATE.md"},
		folders: map[string]string{"LIBRARY_DATA_DIR": "library-data"},
		env:     []string{"REAL_DATA_LOCKED"},
		scripts: []string{"checks/product/real-data"},
	},
}

// Images a job may ask for, built by image.sh. Another image may draw other pictures, so a project
// names the one its accepted pictures belong to.
var images = map[string]bool{Current: true, "50f01a3d58f3874c": true, "747f9238f8e85bc5": true}

const Current = "2d2da74042330bb5"

// Tests is a test command that may run there, as it runs there.
type Tests struct {
	Argv []string
	Log  string // where its output belongs, when the command itself sends it to a file
	bun  bool   // it must print Bun's own result
}

// partTest is how the checks repo's test part runs a product's tests, with the log as its argument.
const partTest = `exec bun test >"$1" 2>&1`

// Can recognises the tests that may go: Bun's own runner with paths inside the checkout, the test part of the
// checks repo, and the scripts a project names. top is the checkout they run in.
func Can(name, top string, argv []string) (Tests, bool) {
	p := projects[name]
	if !p.tests || len(argv) == 0 {
		return Tests{}, false
	}
	base := filepath.Base(argv[0])
	if base == "bash" && len(argv) == 5 && argv[1] == "-c" && argv[2] == partTest && filepath.IsAbs(argv[4]) {
		return Tests{Argv: []string{"bun", "test"}, Log: argv[4], bun: true}, true
	}
	if base == "bash" && len(argv) > 1 {
		inside, err := filepath.Rel(top, argv[1])
		if err != nil || !filepath.IsAbs(argv[1]) {
			inside = argv[1]
		}
		if !slices.Contains(p.scripts, filepath.Clean(inside)) || !here(argv[2:]) {
			return Tests{}, false
		}
		return Tests{Argv: argv}, true
	}
	if base != "bun" {
		return Tests{}, false
	}
	words := argv[1:]
	for len(words) > 0 && words[0] == "--bun" {
		words = words[1:]
	}
	if len(words) == 0 || words[0] != "test" || !here(words[1:]) {
		return Tests{}, false
	}
	return Tests{Argv: argv, bun: true}, true
}

// here is false for arguments that read or write files outside the checkout, or change files in it.
func here(words []string) bool {
	return !slices.ContainsFunc(words, func(w string) bool {
		_, value, _ := strings.Cut(w, "=")
		return filepath.IsAbs(w) || filepath.IsAbs(value) || strings.Contains(w, "..") || strings.HasPrefix(w, "~") ||
			strings.HasPrefix(w, "-u") || strings.HasPrefix(w, "--update") || strings.HasPrefix(w, "--watch") || strings.HasPrefix(w, "--reporter-outfile") || strings.HasPrefix(w, "--coverage")
	})
}

type Result struct {
	Passed bool
	Why    string   // when not passed: what to tell before the Mac does it
	Failed bool     // the tests ran there and did not pass
	Tests  []string // the first of those, as Bun names them
	Cases  []string // random tests among them that found a case which breaks them, with the way to repeat it
	Slow   []string // tests that passed, but not within Bun's own limit
	On     string
	Again  []string // the command that repeats only the files that failed there
	Output []byte   // of a run that failed there
	Sent   bool     // it got a place there
}

// Job is a command that runs in a throwaway VM with a copy of Root.
type Job struct {
	Project string
	Image   string
	Root    string // this folder and below is sent, and is the working folder
	Argv    []string
	Bring   []string // folders under Root whose new and changed files come back
	Memory  int      // MB
	Limit   time.Duration
}
type result struct {
	code            string
	out, err, files []byte
}

// patience is how long tests wait for a place on a server that is full, while this Mac is busy too.
var patience = 10 * time.Minute

// Cleared tells whether the files of a project may leave this Mac.
func Cleared(name string) bool { _, ok := projects[name]; return ok }

// Long tells whether the jobs of a project take long, and so leave the last place of a server free.
func Long(name string) bool { return projects[name].long }

// Run sends the checkout, runs its tests there and prints their output when that is the result: they
// passed, or a random test found a case that breaks it. state
// is told where they run, or why they wait. They stop waiting when free says that this Mac could run
// them now.
func Run(ctx context.Context, name, top, dir string, t Tests, limit time.Duration, state func(on, why string), free func() bool, stdout, stderr io.Writer) Result {
	if top != dir {
		return Result{Why: "only the top folder of a checkout can be sent"}
	}
	p := projects[name]
	if p.since != "" && exec.CommandContext(ctx, "git", "-C", top, "merge-base", "--is-ancestor", p.since, "HEAD").Run() != nil {
		return Result{Why: fmt.Sprintf("this checkout does not contain %.7s, which its tests need there", p.since)}
	}
	version, err := exec.CommandContext(ctx, "bun", "--version").Output()
	if v := strings.TrimSpace(string(version)); err != nil || v != server.Bun {
		return Result{Why: fmt.Sprintf("it has Bun %s, this Mac %q", server.Bun, v)}
	}
	s := servers[0]
	j := Job{Project: name, Image: Current, Root: top, Argv: t.unhurried(), Memory: 4000, Limit: min(limit, cmp.Or(p.limit, 20*time.Minute))}
	ctx, cancel := context.WithTimeout(ctx, j.Limit+10*time.Minute) // to copy, wait and install too
	defer cancel()
	sealed, err := j.Seal(ctx)
	if err != nil {
		return Result{Why: err.Error()}
	}
	defer sealed.Close()
	r, err := attempt(ctx, s, j, sealed, false)
	// A place there mostly comes free sooner than a turn here.
	for until := time.Now().Add(patience); time.Now().Before(until) && errors.As(err, new(server.Full)) && !free(); {
		state("", err.Error())
		select {
		case <-ctx.Done():
		case <-time.After(patience / 60):
		}
		state(s.Name, "")
		r, err = attempt(ctx, s, j, sealed, true)
	}
	switch {
	case err != nil:
		return Result{Why: err.Error()}
	case r.code != "0":
		output := append(r.out, r.err...)
		f := Result{Failed: true, Sent: true, Why: "the tests did not pass there", Tests: failures(output), Cases: cases(output), Output: output}
		if len(f.Cases) == 0 {
			f.Again = t.again(top, output)
		} else if err = t.print(r, stdout, stderr); err != nil { // this is the result
			f.Why = err.Error()
		}
		return f
	case t.bun && !ran.Match(r.err) && !ran.Match(r.out):
		return Result{Sent: true, Why: "it printed no test result"}
	case skipped.Match(r.err) || skipped.Match(r.out):
		// A test may ask for a variable or a program that only this Mac has.
		return Result{Sent: true, Why: "it left tests out there"}
	}
	if err = t.print(r, stdout, stderr); err != nil {
		return Result{Why: err.Error()}
	}
	return Result{Passed: true, On: s.Name, Slow: slow(append(r.out, r.err...))}
}

func (t Tests) print(r result, stdout, stderr io.Writer) error {
	if t.Log == "" {
		stdout.Write(r.out)
		stderr.Write(r.err)
	} else if os.WriteFile(t.Log, append(r.out, r.err...), 0600) != nil {
		return errors.New("its log could not be written")
	}
	return nil
}

// Bun stops a test after 5 s unless told otherwise. It runs half as fast there, and slower still
// beside other jobs, so a test that takes 2 s here may pass that. It gets more time, and is named.
const bunLimit, limitThere = 5 * time.Second, 20 * time.Second

func (t Tests) unhurried() []string {
	i := slices.Index(t.Argv, "test")
	if !t.bun || slices.ContainsFunc(t.Argv, func(w string) bool { return strings.HasPrefix(w, "--timeout") }) {
		return t.Argv
	}
	return slices.Insert(slices.Clone(t.Argv), i+1, "--timeout", strconv.FormatInt(limitThere.Milliseconds(), 10))
}
func slow(output []byte) []string {
	names := []string{}
	for _, m := range timed.FindAllSubmatch(output, -1) {
		if ms, _ := strconv.ParseFloat(string(m[2]), 64); ms > float64(bunLimit.Milliseconds()) && len(names) < 5 {
			names = append(names, string(m[1]))
		}
	}
	return names
}

var timed = regexp.MustCompile(`(?m)^\(pass\) (.+) \[([\d.]+)ms\]$`)

// Check says at once what waiting for a server would not change. It replaces the name "current" by
// the image that has it now, so that the exact one is recorded.
func (j *Job) Check() error {
	if j.Image == "current" {
		j.Image = Current
	}
	if len(j.Argv) > 0 && strings.Contains(j.Argv[0], "=") {
		return errors.New("a variable cannot stand before the command, which is recorded by its name: use env")
	}
	if !images[j.Image] {
		return fmt.Errorf("there is no image %q", j.Image)
	}
	if _, ok := projects[j.Project]; !ok {
		return fmt.Errorf("the files of %s may not leave this Mac", j.Project)
	}
	for i, folder := range j.Bring {
		if filepath.IsAbs(folder) {
			folder, _ = filepath.Rel(j.Root, folder)
		}
		if folder = filepath.Clean(folder); !filepath.IsLocal(folder) || folder == "." {
			return fmt.Errorf("--bring %s is not a folder inside %s", j.Bring[i], j.Root)
		}
		j.Bring[i] = folder
	}
	return nil
}

// InImage runs the job on the first free server and returns its exit code. It never runs on this
// Mac, which would draw other pictures, and waits while no server is free. state is told where the
// job runs, or why it waits.
func (j Job) InImage(ctx context.Context, poll time.Duration, state func(on, why string), stdout, stderr io.Writer) (int, error) {
	sealed, err := j.Seal(ctx)
	if err != nil {
		return 0, err
	}
	defer sealed.Close()
	for failures, again := 0, false; ; again = true {
		reasons, bad := []string{}, false
		for _, s := range servers {
			state(s.Name, "")
			r, err := attempt(ctx, s, j, sealed, again)
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if err == server.ErrLimit {
				return 0, err
			}
			if err == nil {
				// Also after a failure: that is when the pictures of a check are needed.
				if err = Bring(j.Root, j.Bring, r.files); err != nil {
					return 0, fmt.Errorf("its files could not be brought back: %w", err)
				}
				stdout.Write(r.out)
				stderr.Write(r.err)
				return strconv.Atoi(r.code)
			}
			_, b := err.(server.Broken)
			bad = bad || b
			reasons = append(reasons, s.Name+": "+err.Error())
		}
		why := strings.Join(reasons, "; ")
		if bad {
			if failures++; failures == 3 {
				return 0, server.Broken(why)
			}
		}
		state("", "no server is free ("+why+")")
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// attempt runs the sealed job on one server. With ask it first asks for a place, because the last
// answer was no.
func attempt(ctx context.Context, s server.Server, j Job, sealed *os.File, ask bool) (result, error) {
	var out server.Capped
	there := server.Job{Project: j.Project, Image: j.Image, Memory: j.Memory, Limit: j.Limit, Others: queue.Default().OthersWait(j.Project), Spare: Long(j.Project)}
	if ask {
		if err := s.Ready(ctx, there); err != nil {
			return result{}, err
		}
	}
	if err := s.Run(ctx, there, sealed, &out, func(string) {}); err != nil {
		return result{}, err
	}
	r, err := unpack(&out)
	if err != nil {
		return result{}, server.Broken("its result was not complete")
	}
	return r, nil
}

// prepare gives scripts of the checkout a runq that has its turn already: the whole VM is theirs.
// It reads the arguments as the real one does, and never ends well without having run a command.
const prepare = `mkdir -p ~/.local/bin
cat >~/.local/bin/runq <<'RUNQ'
#!/bin/bash
[ "$1" = run ] || { echo "runq: in the VM there is only: runq run" >&2; exit 2; }
shift
while [ $# -gt 0 ]; do
  case $1 in
  --) shift; break ;;
  -*=*) shift ;;
  -*) shift; shift || break ;;
  *) break ;;
  esac
done
[ $# -gt 0 ] || { echo "runq: no command to run" >&2; exit 2; }
exec "$@"
RUNQ
chmod +x ~/.local/bin/runq
exec "$@"`

// there is the command as the VM needs it: the checkout has another place, and so have the tools.
func (j Job) there() []string {
	words := slices.Clone(j.Argv)
	real, _ := filepath.EvalSymlinks(j.Root)
	for i, w := range words {
		for _, root := range []string{real, j.Root} {
			if root != "" {
				w = strings.ReplaceAll(w, root, "/work/src")
			}
		}
		if i == 0 && filepath.IsAbs(w) && !strings.HasPrefix(w, "/work/src/") {
			w = filepath.Base(w)
		}
		words[i] = w
	}
	return words
}

// Bring puts the job's files into its checkout. It writes only plain files in the named folders,
// follows no link, and deletes nothing.
func Bring(root string, folders []string, archive []byte) error {
	if len(folders) == 0 || len(archive) == 0 {
		return nil
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	seen := map[string]bool{".": true}
	for t := tar.NewReader(bytes.NewReader(archive)); ; {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		inside := slices.ContainsFunc(folders, func(f string) bool { return strings.HasPrefix(name, f+"/") })
		if h.Typeflag != tar.TypeReg || !filepath.IsLocal(name) || !inside || slices.Contains(strings.Split(name, "/"), ".git") {
			return fmt.Errorf("%q does not belong there", h.Name)
		}
		b, err := io.ReadAll(t)
		if err != nil {
			return err
		}
		if err = realFolder(dir, filepath.Dir(name), seen, true); err != nil {
			return err
		}
		dir.Remove(name + ".runq-new")
		f, err := dir.OpenFile(name+".runq-new", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return err
		}
		_, err = f.Write(b)
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			return err
		}
		if err = dir.Rename(name+".runq-new", name); err != nil {
			return err
		}
	}
}

// Parts reads a small archive whole, by name.
func Parts(r io.Reader) (map[string][]byte, error) {
	parts := map[string][]byte{}
	for t := tar.NewReader(r); ; {
		h, err := t.Next()
		if err == io.EOF {
			return parts, nil
		}
		if err != nil {
			return nil, err
		}
		if parts[h.Name], err = io.ReadAll(t); err != nil {
			return nil, err
		}
	}
}

// unpack reads the job's output, files and exit code.
func unpack(r io.Reader) (result, error) {
	parts, err := Parts(r)
	if err != nil {
		return result{}, err
	}
	code := strings.TrimSpace(string(parts["exit"]))
	if code == "" {
		return result{}, errors.New("no exit code")
	}
	return result{code, parts["out"], parts["err"], parts["files"]}, nil
}

// again is the command for only the files with a failed test, or nothing when they cannot be told or an
// option may mean something else for them. It can confirm a failure, but never prove a pass: a test may
// fail only beside another file, and a run may fail without naming a test.
func (t Tests) again(top string, output []byte) []string {
	i := slices.Index(t.Argv, "test")
	if !t.bun || i < 0 {
		return nil
	}
	options := []string{}
	for rest := t.Argv[i+1:]; len(rest) > 0; rest = rest[1:] {
		switch w := rest[0]; {
		case strings.HasPrefix(w, "--timeout="):
			options = append(options, w)
		case w == "--timeout" && len(rest) > 1:
			options, rest = append(options, w, rest[1]), rest[1:]
		case strings.HasPrefix(w, "-"):
			return nil
		}
	}
	files, file := []string{}, ""
	for line := range strings.Lines(string(output)) {
		line = strings.TrimSuffix(line, "\n")
		if m := testFile.FindStringSubmatch(line); m != nil {
			file = m[1]
		} else if failed.MatchString(line) && !slices.Contains(files, "./"+file) {
			if fi, err := os.Lstat(filepath.Join(top, file)); file == "" || !filepath.IsLocal(file) || err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			files = append(files, "./"+file)
		}
	}
	if len(files) == 0 {
		return nil
	}
	words := append(options, files...)
	if t.Log != "" { // in a form that the queue knows as plain tests
		return append([]string{"bash", "-c", `exec bun test "${@:2}" >"$1" 2>&1`, "_", t.Log}, words...)
	}
	return append(slices.Clone(t.Argv[:i+1]), words...)
}

// Bun prints this line above the results of a file.
var testFile = regexp.MustCompile(`^([^\s:][^:]*\.[cm]?[jt]sx?):$`)

// failures names at most five tests that failed. Bun lists them again at the end.
func failures(output []byte) []string {
	names := []string{}
	for _, m := range failed.FindAllSubmatch(output, -1) {
		if name := string(m[1]); len(names) < 5 && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

var failed = regexp.MustCompile(`(?m)^\(fail\) (.+?)(?: \[[\d.]+m?s\])?$`)

// cases names the tests of fast-check that found a counterexample. A second run draws other cases, so
// its pass says nothing about this one. Only fast-check's own time limit may be the server's fault.
func cases(output []byte) []string {
	found, from := []string{}, 0
	for _, at := range verdict.FindAllSubmatchIndex(output, -1) {
		block := output[from:at[0]]
		from = at[1]
		m := counterexample.FindSubmatch(block)
		if m == nil || at[2] < 0 || bytes.Contains(block, []byte("Property timeout: exceeded limit of ")) {
			continue
		}
		if c := string(output[at[2]:at[3]]) + ": " + string(m[1]); !slices.Contains(found, c) {
			found = append(found, c)
		}
	}
	return found
}

// verdict ends what Bun prints about one test; its name is kept when it failed.
var verdict = regexp.MustCompile(`(?m)^\((?:(?:pass|skip|todo)\) .+|fail\) (.+?)(?: \[[\d.]+m?s\])?)$`)

var counterexample = regexp.MustCompile(`Property failed after \d+ tests\n\s*(\{ seed: .+\})`)

// Bun ends every whole run with this line.
var ran = regexp.MustCompile(`(?m)^Ran \d+ tests? across \d+ files?\.`)

// It counts tests that were left out before that.
var skipped = regexp.MustCompile(`(?m)^ *[1-9]\d* (skip|todo)$`)
