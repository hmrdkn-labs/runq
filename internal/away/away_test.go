package away

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hmrdkn-labs/runq/internal/away/server"
)

func TestCan(t *testing.T) {
	projects["school"] = project{tests: true, scripts: []string{"checks/product/real-data"}}
	defer delete(projects, "school")
	for command, want := range map[string]bool{
		"bun test": true, "bun --bun test tests/web": true, "/Users/x/.bun/bin/bun test --timeout 60000": true,
		"bun run test": false, "bun test /tmp/x.test.ts": false, "bun test ../other": false, "bun test -u": false, "bun test --update-snapshots": false,
		"bun test --reporter-outfile=x.xml": false, "bun test --preload=/x.ts": false, "bun test --watch": false, "bun x.ts": false, "bash -c x": false, "bun": false,
		"bash /r/checks/product/real-data tests/real": true, "bash checks/product/real-data": true, "bash /r/checks/product/real-data /tmp/x": false,
		"bash /tmp/checks/product/real-data": false, "bash /r/checks/product/other": false, "bash /tmp/all.sh": false, "bash": false,
	} {
		if _, got := Can("school", "/r", strings.Fields(command)); got != want {
			t.Errorf("%q: %t", command, got)
		}
	}
	part := []string{"bash", "-c", partTest, "_", "/var/x/log"}
	if got, ok := Can("school", "/r", part); !ok || got.Log != "/var/x/log" || !slices.Equal(got.Argv, []string{"bun", "test"}) {
		t.Error("the checks repo's test part", got, ok)
	}
	part[2] = `exec bun test >"$1"; rm -rf x`
	if _, ok := Can("school", "/r", part); ok {
		t.Error("another script was taken for the checks repo's test part")
	}
	for _, name := range []string{"other", "checks"} { // the second may leave, but asks for an image
		if _, ok := Can(name, "/r", []string{"bun", "test"}); ok {
			t.Error(name, "was sent")
		}
	}
}

// A project's tests go only from a checkout with the commit they need, for as long as they may take,
// and leave a place free.
func TestSince(t *testing.T) {
	dir := checkout(t, `for a; do last=$a; done
case $last in *"'send'"*) cat >/dev/null; echo /x/run.1 ;; *) echo "$last" | tail -n 1 >"$SENT"; exit 75 ;; esac`)
	sent := filepath.Join(t.TempDir(), "sent")
	t.Setenv("SENT", sent)
	head, _ := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	defer delete(projects, "school")
	for since, want := range map[string]bool{strings.TrimSpace(string(head)): true, "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567": false} {
		os.Remove(sent)
		projects["school"] = project{tests: true, since: since, limit: 90 * time.Minute, long: true}
		r := Run(context.Background(), "school", dir, dir, Tests{Argv: []string{"bun", "test"}, bun: true}, 2*time.Hour, func(string, string) {}, func() bool { return false }, io.Discard, io.Discard)
		b, _ := os.ReadFile(sent)
		if got := strings.Contains(string(b), "'5400' 'school' 'always'"); got != want || !want && !strings.Contains(r.Why, "does not contain 0a1b2c3") {
			t.Errorf("%s: sent %q, %+v", since, b, r)
		}
	}
}

func TestUnhurried(t *testing.T) {
	for command, want := range map[string]string{
		"bun test": "bun test --timeout 20000", "bun --bun test tests/web": "bun --bun test --timeout 20000 tests/web",
		"bun test --timeout 60000": "bun test --timeout 60000", "bun test --timeout=9 x": "bun test --timeout=9 x",
	} {
		if got := strings.Join(Tests{Argv: strings.Fields(command), bun: true}.unhurried(), " "); got != want {
			t.Errorf("%q: %q", command, got)
		}
	}
	script := Tests{Argv: []string{"bash", "checks/product/real-data", "test"}}
	if !slices.Equal(script.unhurried(), script.Argv) {
		t.Error("a script got Bun's option")
	}
	if got := slow([]byte("(pass) quick [4999.99ms]\n(pass) long [x] [5400.12ms]\n(fail) other [9000.00ms]\n")); !slices.Equal(got, []string{"long [x]"}) {
		t.Errorf("%q", got)
	}
}

// Only files that are named and are here run again.
func TestAgain(t *testing.T) {
	top := t.TempDir()
	os.MkdirAll(filepath.Join(top, "tests/a"), 0755)
	for _, f := range []string{"tests/a/one.test.ts", "tests/three.spec.tsx"} {
		os.WriteFile(filepath.Join(top, f), nil, 0644)
	}
	const one = "\ntests/a/one.test.ts:\nerror: x\n      at /work/src/tests/a/one.test.ts:1:8\n(pass) ok [0.05ms]\n(fail) bad [0.05ms]\n(fail) worse\n"
	const three = "\ntests/three.spec.tsx:\n(fail) g > in [0.04ms]\n"
	for name, c := range map[string]struct{ argv, output, want string }{
		"two files":             {"bun test", one + three, "bun test ./tests/a/one.test.ts ./tests/three.spec.tsx"},
		"named files go":        {"bun --bun test --timeout 9 tests", three, "bun --bun test --timeout 9 ./tests/three.spec.tsx"},
		"repeated at the end":   {"bun test", one + three + "\n3 tests failed:\n(fail) bad\n(fail) worse\n(fail) g > in\n", "bun test ./tests/a/one.test.ts ./tests/three.spec.tsx"},
		"no file above":         {"bun test", "(fail) bad\n", ""},
		"file is not here":      {"bun test", "tests/gone.test.ts:\n(fail) bad\n", ""},
		"file is outside":       {"bun test", "../x.test.ts:\n(fail) bad\n", ""},
		"it stops at the first": {"bun test --bail", three, ""},
		"only some tests":       {"bun test -t g", three, ""},
		"no test failed":        {"bun test", "error: x\n", ""},
	} {
		if got := strings.Join((Tests{Argv: strings.Fields(c.argv), bun: true}).again(top, []byte(c.output)), " "); got != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := (Tests{Argv: []string{"bash", "checks/product/real-data", "test"}}).again(top, []byte(three)); got != nil {
		t.Error("a script:", got)
	}
	// the checks repo's part reads the log, whatever is in its name.
	log := filepath.Join(t.TempDir(), "a log")
	argv := Tests{Argv: []string{"bun", "test"}, Log: log, bun: true}.again(top, []byte(three))
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "bun"), []byte("#!/bin/sh\necho \"$@\"\n"), 0755)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatal(err, string(out))
	}
	if b, _ := os.ReadFile(log); string(b) != "test ./tests/three.spec.tsx\n" {
		t.Errorf("%q", b)
	}
}
func TestFailures(t *testing.T) {
	got := failures([]byte("(pass) fine [1.00ms]\n(fail) a [b] c [5001.74ms]\n(fail) (unnamed) [0.14ms]\n\n2 tests failed:\n(fail) a [b] c [5001.74ms]\n(fail) slow [1.2s]\nx (fail) y\n"))
	if !slices.Equal(got, []string{"a [b] c", "(unnamed)", "slow"}) {
		t.Fatalf("%q", got)
	}
}

// A random test that found a counterexample has failed, whatever other cases say later.
func TestCases(t *testing.T) {
	const found = "error: Property failed after 1421 tests\n{ seed: -14, path: \"1420:2\", endOnFailure: true }\nCounterexample: [[{\"a\":1}]]\nShrunk 7 time(s)\n"
	const want = `pairs [a]: { seed: -14, path: "1420:2", endOnFailure: true }`
	for name, c := range map[string]struct {
		output string
		want   []string
	}{
		"found, and repeated at the end": {"(pass) x [1ms]\n" + found + "(fail) pairs [a] [132.30ms]\n\n1 tests failed:\n" + found + "(fail) pairs [a] [132.30ms]\n", []string{want}},
		"beside a plain failure":         {"error: x\n(fail) plain [1.00ms]\n" + found + "(fail) pairs [a]\n", []string{want}},
		"a plain failure after it":       {found + "(fail) pairs [a]\nerror: x\n(fail) plain [1.00ms]\n", []string{want}},
		"a plain failure":                {"error: expect(received).toBe(expected)\n(fail) pairs [1.00ms]\n", []string{}},
		"its own time limit":             {found + "Got error: Property timeout: exceeded limit of 100 milliseconds\n(fail) pairs [1.00ms]\n", []string{}},
		"a passing test prints it":       {found + "(pass) shows its message [1.00ms]\nerror: x\n(fail) plain\n", []string{}},
		"interrupted":                    {"error: Property interrupted after 9 tests\n{ seed: 3 }\n(fail) pairs\n", []string{}},
	} {
		if got := cases([]byte(c.output)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// checkout makes a repo with one committed file, and puts a stand-in for ssh first on the PATH.
func checkout(t *testing.T, ssh string) string {
	t.Helper()
	dir, bin := t.TempDir(), t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	os.WriteFile(filepath.Join(dir, "a.ts"), bytes.Repeat([]byte("1\n"), 1<<20), 0644) // more than a pipe holds
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored\n"), 0644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s", out)
		}
	}
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/bash\n"+ssh), 0755)
	os.WriteFile(filepath.Join(bin, "bun"), []byte("#!/bin/sh\necho 1.4.4\n"), 0755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return dir
}

func TestOpen(t *testing.T) {
	dir := checkout(t, "")
	seal := func() error {
		_, err := sealing(Job{Project: "checks", Root: dir, Argv: []string{"x"}})
		return err
	}
	os.WriteFile(filepath.Join(dir, "ignored"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(dir, "new.ts"), []byte("x"), 0644)
	s, err := open(context.Background(), dir, nil)
	slices.Sort(s.files)
	if err != nil || !slices.Equal(s.files, []string{".gitignore", "a.ts", "new.ts"}) || s.owns {
		t.Fatal(s.files, err)
	}
	write(t, dir, dataEnv, "ACCOUNT_KEY\n") // names of variables only
	write(t, dir, ".env.example", "KEY=\n")
	if err := seal(); err != nil {
		t.Error(err)
	}
	for _, name := range []string{".env", ".env.local", "prod.env", ".dev.vars", "deploy.pem", "AuthKey_X.p8", "data/school.sqlite", "data/school.sqlite-wal", "id_ed25519"} {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0755)
		os.WriteFile(filepath.Join(dir, name), []byte("x"), 0644)
		if seal() == nil {
			t.Errorf("%s would leave this Mac", name)
		}
		os.Remove(filepath.Join(dir, name))
	}
	os.WriteFile(filepath.Join(dir, "a.ts"), []byte("const t = 'ghp_"+"0a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R'"), 0644)
	if seal() == nil {
		t.Error("a changed file with a token would leave this Mac")
	}
}

// Only a whole passing run counts. Every other end leaves the job to this Mac, and says why.
func TestRun(t *testing.T) {
	send := `case "$*" in *"runq-away 'send'"*) cat >"$SENT"; echo /x/run.1; exit;; esac; `
	t.Setenv("SENT", filepath.Join(t.TempDir(), "sent.tar"))
	patience = time.Second
	// back is the archive a VM's run ends with.
	back := func(code, errs string) string {
		return `cd "$(mktemp -d)"; echo ` + code + ` >exit; printf '` + errs + `' >err; : >out; : >files; tar -cf - out err files exit`
	}
	for name, c := range map[string]struct {
		ssh            string
		passed, failed bool
		why            string
		free           bool
	}{
		"passed":       {send + back("0", ` 2 pass\nRan 2 tests across 1 file. [1.00ms]\n`), true, false, "", false},
		"no result":    {send + back("0", ""), false, false, "it printed no test result", false},
		"cut short":    {send + back("0", "x") + ` | head -c 700`, false, false, "its result was not complete", false},
		"nothing back": {send + `exit 0`, false, false, "its result was not complete", false},
		"left out":     {send + back("0", ` 1 pass\n 1 skip\n 0 fail\nRan 2 tests across 1 file. [1.00ms]\n`), false, false, "it left tests out there", false},
		"failed":       {send + back("1", `Ran 2 tests across 1 file. [1.00ms]\n`), false, true, "the tests did not pass there", false},
		"random case":  {send + back("1", `Property failed after 3 tests\n{ seed: 1, path: "2" }\n(fail) a\nRan 2 tests across 1 file. [1.00ms]\n`), false, true, "the tests did not pass there", false},
		"gave way":     {send + `echo "runq-away: someone is using it" >&2; echo "line 1: Killed" >&2; exit 75`, false, false, "someone is using it", false},
		"full, then free": {send + `n=$(cat "$SENT.n" 2>/dev/null || echo 0); echo $((n+1)) >"$SENT.n"; [ $n -lt 2 ] && { echo "runq-away: 5 jobs run there already" >&2; exit 77; }; ` +
			back("0", `Ran 2 tests across 1 file. [1.00ms]\n`), true, false, "", false},
		"full, but this Mac is free": {send + `[ -e "$SENT.once" ] && { echo "runq-away: it waited" >&2; exit 75; }; touch "$SENT.once"; echo "runq-away: 5 jobs run there already" >&2; exit 77`, false, false, "5 jobs run there already", true},
		"always full":                {send + `echo "runq-away: 5 jobs run there already" >&2; exit 77`, false, false, "5 jobs run there already", false},
		"taken before":               {`echo "runq-away: its graphics card is in use" >&2; exit 75`, false, false, "its graphics card is in use", false},
		"off":                        {`exit 255`, false, false, "it does not answer", false},
		"lost":                       {send + `exit 255`, false, false, "it does not answer", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := checkout(t, c.ssh)
			var out, errs bytes.Buffer
			r := Run(context.Background(), "shop", dir, dir, Tests{Argv: []string{"bun", "test"}, bun: true}, time.Minute, func(string, string) {}, func() bool { return c.free }, &out, &errs)
			if r.Passed != c.passed || r.Failed != c.failed || r.Why != c.why {
				t.Fatalf("%+v", r)
			}
			if printed := out.Len()+errs.Len() > 0; printed != (c.passed || name == "random case") || (name == "random case") != (len(r.Cases) == 1) {
				t.Fatalf("printed %q %q", out.String(), errs.String())
			}
			if c.passed {
				in, _ := os.Open(os.Getenv("SENT"))
				sent := map[string]string{}
				for r := tar.NewReader(in); ; {
					h, err := r.Next()
					if err != nil {
						break
					}
					b, _ := io.ReadAll(r)
					sent[h.Name] = string(b)
				}
				if !strings.HasSuffix(sent["job/argv"], "\x00env\x00CHECK_IMAGE="+Current+"\x00bun\x00test\x00--timeout\x0020000\x00") || len(sent["src/a.ts"]) != 2<<20 {
					t.Fatalf("sent %q, %d bytes", sent["job/argv"], len(sent["src/a.ts"]))
				}
			}
		})
	}
}

func TestCheck(t *testing.T) {
	for name, c := range map[string]struct {
		image, project, bring string
		ok                    bool
	}{
		"fine":           {Current, "checks", "tests/ui/accepted", true},
		"by name":        {"current", "checks", "out", true},
		"absolute":       {Current, "checks", "/r/x/out", true},
		"unknown image":  {"0123456789abcdef", "checks", "out", false},
		"not on list":    {Current, "other", "out", false},
		"outside":        {Current, "checks", "../out", false},
		"other absolute": {Current, "checks", "/r/y/out", false},
		"everything":     {Current, "checks", ".", false},
	} {
		j := Job{Project: c.project, Image: c.image, Root: "/r/x", Bring: []string{c.bring}, Argv: []string{"./a.sh", "B=c"}}
		if err := j.Check(); (err == nil) != c.ok || c.ok && (filepath.IsAbs(j.Bring[0]) || j.Image != Current) {
			t.Errorf("%s: %v %v", name, err, j.Bring)
		}
	}
	if j := (Job{Project: "checks", Image: Current, Argv: []string{"TOKEN=x", "./a.sh"}}); j.Check() == nil {
		t.Error("a variable would be recorded as the command's name")
	}
}

// A script in the VM may call runq, which has nothing to wait for there but must not swallow a command.
func TestRunqInTheVM(t *testing.T) {
	for script, want := range map[string]int{
		"runq run --class test false": 1, "runq run --class test -- false": 1, "runq run --class=test false": 1, "runq run -class test --limit 5m bash -c 'exit 7'": 7,
		"runq run --class test -- true": 0, "runq run true": 0, "runq run -- test -- = --": 0,
		"runq run --class test": 2, "runq run --class": 2, "runq run --": 2, "runq run": 2, "runq": 2, "runq status": 2,
	} {
		cmd := exec.Command("bash", "-c", prepare, "runq-away", "env", "bash", "-c", `PATH=$HOME/.local/bin:$PATH; `+script)
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
		cmd.Run()
		if got := cmd.ProcessState.ExitCode(); got != want {
			t.Errorf("%s: %d, not %d", script, got, want)
		}
	}
}
func TestThere(t *testing.T) {
	got := Job{Root: "/r/x", Argv: []string{"/Users/x/.bun/bin/bun", "--bun", "/r/x/checks/ts/ui.mjs", "--out=/r/x/o"}}.there()
	if want := []string{"bun", "--bun", "/work/src/checks/ts/ui.mjs", "--out=/work/src/o"}; !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if got := (Job{Root: "/r/x", Argv: []string{"/r/x/run.sh"}}).there(); got[0] != "/work/src/run.sh" {
		t.Fatal(got)
	}
}

type entry struct {
	name string
	kind byte
}

func archive(entries ...entry) []byte {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: 0644, Linkname: "/etc/passwd"}
		if e.kind == tar.TypeReg {
			h.Size, h.Linkname = 3, ""
		}
		w.WriteHeader(h)
		if e.kind == tar.TypeReg {
			w.Write([]byte("new"))
		}
	}
	w.Close()
	return b.Bytes()
}

// The VM ran code that was not checked, so its archive may name anything.
func TestBring(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(root, "out"), 0755)
	os.WriteFile(filepath.Join(root, "out/kept"), []byte("old"), 0644)
	os.WriteFile(filepath.Join(root, "out/changed"), []byte("old"), 0644)
	if err := Bring(root, []string{"out"}, archive(entry{"out/changed", tar.TypeReg}, entry{"out/deep/er/added", tar.TypeReg})); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"out/kept": "old", "out/changed": "new", "out/deep/er/added": "new"} {
		if b, _ := os.ReadFile(filepath.Join(root, name)); string(b) != want {
			t.Errorf("%s: %q", name, b)
		}
	}
	os.Symlink(elsewhere, filepath.Join(root, "out/link"))
	for _, e := range []entry{{"package.json", tar.TypeReg}, {"out/../package.json", tar.TypeReg}, {"../x", tar.TypeReg}, {"/tmp/x", tar.TypeReg}, {"outer/x", tar.TypeReg}, {"out/l", tar.TypeSymlink}, {"out/link/x", tar.TypeReg}} {
		if Bring(root, []string{"out"}, archive(e)) == nil {
			t.Errorf("%q was written", e.name)
		}
	}
	if left, _ := os.ReadDir(elsewhere); len(left) > 0 {
		t.Error("written outside the checkout")
	}
	// Nor in another folder of it, by way of a committed link, or through a file it is about to write.
	write(t, root, "src/keep", "old")
	os.Symlink("../src", filepath.Join(root, "out/sub"))
	os.Symlink("../src/keep", filepath.Join(root, "out/x.runq-new"))
	if Bring(root, []string{"out"}, archive(entry{"out/sub/keep", tar.TypeReg})) == nil || Bring(root, []string{"out"}, archive(entry{"out/sub/new/er", tar.TypeReg})) == nil {
		t.Error("a link in the named folder was followed")
	}
	if err := Bring(root, []string{"out"}, archive(entry{"out/x", tar.TypeReg})); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "src/keep")); string(b) != "old" {
		t.Error("a file outside the named folder was changed")
	}
	if left, _ := os.ReadDir(filepath.Join(root, "src")); len(left) != 1 {
		t.Error("something was made outside the named folder")
	}
}

func TestInImage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BACK", filepath.Join(home, "back.tar"))
	t.Setenv("COUNT", filepath.Join(home, "count"))
	var back bytes.Buffer
	w := tar.NewWriter(&back)
	files := archive(entry{"out/a.current.png", tar.TypeReg})
	for name, b := range map[string][]byte{"out": []byte("said"), "err": nil, "files": files, "exit": []byte("3\n")} {
		w.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(b))})
		w.Write(b)
	}
	w.Close()
	os.WriteFile(os.Getenv("BACK"), back.Bytes(), 0644)
	send := `case "$*" in *"runq-away 'send'"*) cat >/dev/null; echo /x/run.1; exit;; esac; `
	busyPC := `case "$*" in *@workstation*) echo "runq-away: someone is using it" >&2; exit 75;; esac; `
	for name, c := range map[string]struct {
		ssh   string
		code  int
		err   string
		files bool
		saw   string
	}{
		"failed on the second server": {busyPC + send + `cat "$BACK"`, 3, "", true, "workstation, homelab"},
		"waits, then runs": {`n=$(cat "$COUNT" 2>/dev/null || echo 0); echo $((n+1)) >"$COUNT"; [ $n -lt 2 ] && exit 255; ` + send + `cat "$BACK"`, 3, "", true,
			"workstation, homelab, no server is free (workstation: it does not answer; homelab: it does not answer), workstation"},
		"time limit":   {send + `echo "runq-away: it passed its time limit of 1 s there" >&2; exit 124`, 0, server.ErrLimit.Error(), false, "workstation"},
		"never works":  {send + `echo "runq-away: the packages could not be installed: x" >&2; exit 76`, 0, "workstation: the packages could not be installed: x; homelab: the packages could not be installed: x", false, ""},
		"private file": {`touch "$COUNT.reached"; exit 1`, 0, "the checkout has a private file (.env)", false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := checkout(t, c.ssh)
			if name == "private file" {
				os.WriteFile(filepath.Join(dir, ".env"), []byte("x"), 0644)
			}
			saw := []string{}
			var out, errs bytes.Buffer
			j := Job{Image: Current, Root: dir, Argv: []string{"bun", "x"}, Bring: []string{"out"}, Memory: 1, Limit: time.Second}
			code, err := j.InImage(context.Background(), 10*time.Millisecond, func(on, why string) { saw = append(saw, on+why) }, &out, &errs)
			if code != c.code || (err == nil) != (c.err == "") || err != nil && err.Error() != c.err {
				t.Fatalf("%d %v", code, err)
			}
			if got := strings.Join(saw, ", "); c.saw != "" && got != c.saw {
				t.Errorf("saw %q", got)
			}
			if _, e := os.Stat(filepath.Join(dir, "out/a.current.png")); (e == nil) != c.files || c.files != (out.String() == "said") {
				t.Errorf("files %v, output %q", e, out.String())
			}
			if _, e := os.Stat(os.Getenv("COUNT") + ".reached"); e == nil {
				t.Error("a server was asked before the checkout was looked at")
			}
		})
	}
}
