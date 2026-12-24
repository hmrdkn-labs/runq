package hub

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hmrdkn-labs/runq/internal/away/server"
)

type run = func(context.Context, server.Job, *os.File, io.Writer, func(string)) error

// ends makes a job end with this exit code after it took its place.
func ends(code string) run {
	return func(_ context.Context, _ server.Job, _ *os.File, out io.Writer, _ func(string)) error {
		t := tar.NewWriter(out)
		for _, part := range [][2]string{{"out", "said"}, {"err", ""}, {"files", ""}, {"exit", code + "\n"}} {
			t.WriteHeader(&tar.Header{Name: part[0], Mode: 0600, Size: int64(len(part[1]))})
			t.Write([]byte(part[1]))
		}
		return t.Close()
	}
}

func open(t *testing.T, dir string, r run) *Hub {
	t.Helper()
	h, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h.run, h.poll = r, 5*time.Millisecond
	return h
}
func work(t *testing.T, h *Hub) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Work(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}
func put(t *testing.T, h *Hub, repo string) *entry {
	t.Helper()
	id, err := h.Add(Pack(Order{Repo: repo, Limit: 60}, strings.NewReader("sealed"), 6))
	if err != nil {
		t.Fatal(err)
	}
	return h.jobs[id]
}
func wait(t *testing.T, j *entry) {
	t.Helper()
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatal("it did not end")
	}
}
func onDisk(t *testing.T, h *Hub, id string) (j Job) {
	t.Helper()
	b, err := os.ReadFile(h.path(id, "job.json"))
	if err != nil || json.Unmarshal(b, &j) != nil {
		t.Fatal(err)
	}
	return j
}
func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestOrder(t *testing.T) {
	dir := t.TempDir()
	began := make(chan string, 9)
	h := open(t, dir, nil)
	names := map[int64]string{}
	h.run = func(ctx context.Context, j server.Job, f *os.File, out io.Writer, p func(string)) error {
		began <- names[int64(j.Memory)]
		return ends("0")(ctx, j, f, out, p)
	}
	os.WriteFile(filepath.Join(dir, "settings"), []byte("first shop chat\n"), 0600)
	all := []*entry{}
	for i, name := range []string{"checks 1", "chat 1", "checks 2", "shop 1", "shop 2"} {
		repo, _, _ := strings.Cut(name, " ")
		j := put(t, h, repo)
		j.Memory, names[int64(i)] = i, name
		all = append(all, j)
		time.Sleep(2 * time.Millisecond)
	}
	work(t, h)
	for _, j := range all {
		wait(t, j)
	}
	close(began)
	got := []string{}
	for name := range began {
		got = append(got, name)
	}
	if want := []string{"chat 1", "shop 1", "shop 2", "checks 1", "checks 2"}; !slices.Equal(got, want) {
		t.Fatal(got)
	}
}

// A full server holds all jobs, and none passes the first.
func TestFull(t *testing.T) {
	tries := []int{}
	h := open(t, t.TempDir(), nil)
	h.run = func(ctx context.Context, j server.Job, f *os.File, out io.Writer, p func(string)) error {
		if tries = append(tries, j.Memory); len(tries) < 4 {
			return server.Full("3 jobs run there already")
		}
		return ends("7")(ctx, j, f, out, p)
	}
	a, b := put(t, h, "checks"), put(t, h, "checks")
	a.Memory, b.Memory = 1, 2
	stop := work(t, h)
	wait(t, a)
	wait(t, b)
	stop()
	if !slices.Equal(tries, []int{1, 1, 1, 1, 2}) || a.Outcome != "failed" || a.Exit != 7 || a.Why != "" {
		t.Fatal(tries, a.Job)
	}
}

func TestEnds(t *testing.T) {
	for name, c := range map[string]struct {
		run     run
		outcome string
		exit    int
	}{
		"pass":  {ends("0"), "finished", 0},
		"fail":  {ends("7"), "failed", 7},
		"limit": {func(context.Context, server.Job, *os.File, io.Writer, func(string)) error { return server.ErrLimit }, "not finished on homelab", 124},
		"broken": {func(context.Context, server.Job, *os.File, io.Writer, func(string)) error {
			return server.Broken("the packages could not be installed: line of a file")
		}, "not done there", 125},
		"cut": {func(_ context.Context, _ server.Job, _ *os.File, out io.Writer, _ func(string)) error {
			out.Write([]byte("x"))
			return nil
		}, "not done there", 125},
	} {
		t.Run(name, func(t *testing.T) {
			h := open(t, t.TempDir(), c.run)
			j := put(t, h, "checks")
			work(t, h)
			wait(t, j)
			got := onDisk(t, h, j.ID)
			if got.Outcome != c.outcome || got.Exit != c.exit || got.Ended == 0 || strings.Contains(got.Why, "line of a file") {
				t.Errorf("%+v", got)
			}
			if exists(h.path(j.ID, "input.tar")) {
				t.Error("the input is still there")
			}
		})
	}
}

// With "also workstation" a job goes there first. When that did not do it, homelab does, and nothing
// of the first try is left.
func TestWorkstation(t *testing.T) {
	type fast = func(context.Context, server.Job, *os.File, io.Writer, server.Live) error
	begins := func(live server.Live) {
		live("started", nil)
		live("peak", []byte("900"))
		live("live-out", []byte("half"))
	}
	for name, c := range map[string]struct {
		settings string
		fast     fast
		server   string
		exit     int
		peak     int64
	}{
		"passes there": {"also workstation\n", func(ctx context.Context, j server.Job, f *os.File, out io.Writer, live server.Live) error {
			begins(live)
			return ends("0")(ctx, j, f, out, nil)
		}, "workstation", 0, 900},
		"fails there": {"first x\nalso workstation\n", func(ctx context.Context, j server.Job, f *os.File, out io.Writer, live server.Live) error {
			begins(live)
			return ends("3")(ctx, j, f, out, nil)
		}, "workstation", 3, 900},
		"too slow there": {"also workstation\n", func(_ context.Context, _ server.Job, _ *os.File, _ io.Writer, live server.Live) error {
			begins(live)
			return server.ErrLimit
		}, "workstation", 124, 900},
		"gave way": {"also workstation\n", func(_ context.Context, _ server.Job, _ *os.File, out io.Writer, live server.Live) error {
			begins(live)
			out.Write([]byte("half an archive"))
			return server.Busy("someone is using it")
		}, "homelab", 5, 0},
		"full":     {"also workstation\n", func(context.Context, server.Job, *os.File, io.Writer, server.Live) error { return server.Full("full") }, "homelab", 5, 0},
		"not used": {"first x\n", func(context.Context, server.Job, *os.File, io.Writer, server.Live) error { panic("used") }, "homelab", 5, 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			os.WriteFile(filepath.Join(dir, "settings"), []byte(c.settings), 0600)
			h := open(t, dir, ends("5"))
			h.fast = c.fast
			j := put(t, h, "checks")
			work(t, h)
			wait(t, j)
			got := onDisk(t, h, j.ID)
			if got.Server != c.server || got.Exit != c.exit || got.PeakMB != c.peak {
				t.Errorf("%+v", got)
			}
			if out, _ := os.ReadFile(h.path(j.ID, "out")); c.exit != 124 && string(out) != "said" {
				t.Errorf("out %q", out)
			}
		})
	}
}

// A second try must not end with the files of the first.
func TestFilesOfATryBefore(t *testing.T) {
	tries := 0
	h := open(t, t.TempDir(), func(_ context.Context, _ server.Job, _ *os.File, out io.Writer, _ func(string)) error {
		if tries++; tries == 1 {
			w := tar.NewWriter(out) // cut before its exit code
			w.WriteHeader(&tar.Header{Name: "files", Mode: 0600, Size: 5})
			w.Write([]byte("first"))
			return w.Flush()
		}
		return server.ErrLimit
	})
	j := put(t, h, "checks")
	work(t, h)
	wait(t, j)
	if tries != 2 || j.Exit != 124 || exists(h.path(j.ID, "files")) {
		t.Fatalf("%d tries, %+v, files %t", tries, j.Job, exists(h.path(j.ID, "files")))
	}
}

// With a full disk the hub is at fault, and says so.
func TestCannotStore(t *testing.T) {
	h := open(t, t.TempDir(), nil)
	os.Chmod(h.path(""), 0500)
	defer os.Chmod(h.path(""), 0700)
	w := httptest.NewRecorder()
	h.handler().ServeHTTP(w, httptest.NewRequest("POST", "/jobs", Pack(Order{Repo: "checks", Limit: 60}, strings.NewReader("sealed"), 6)))
	if w.Code != http.StatusInsufficientStorage {
		t.Fatal(w.Code, w.Body)
	}
}

func TestCancel(t *testing.T) {
	began := make(chan bool, 1)
	h := open(t, t.TempDir(), func(ctx context.Context, _ server.Job, _ *os.File, _ io.Writer, _ func(string)) error {
		began <- true
		<-ctx.Done()
		return server.Busy("the connection was lost")
	})
	runs, waits := put(t, h, "checks"), put(t, h, "checks")
	work(t, h)
	<-began
	for _, j := range []*entry{waits, runs} {
		if !h.Cancel(j) || onDisk(t, h, j.ID).Exit != 130 || exists(h.path(j.ID, "input.tar")) {
			t.Errorf("%+v", j.Job)
		}
	}
}

func TestRestart(t *testing.T) {
	dir := t.TempDir()
	began := make(chan bool, 1)
	hangs := func(ctx context.Context, _ server.Job, _ *os.File, _ io.Writer, _ func(string)) error {
		began <- true
		<-ctx.Done()
		return server.Busy("the connection was lost")
	}
	h := open(t, dir, hangs)
	a := put(t, h, "checks")
	stopIt := func(h *Hub) { // while the job has its place
		stop := work(t, h)
		<-began
		h.mu.Lock()
		j := h.jobs[a.ID]
		j.Started = time.Now().Unix()
		h.save(j)
		h.mu.Unlock()
		stop()
	}
	stopIt(h)
	half := newID() // it was still coming in
	os.MkdirAll(h.path(half), 0700)
	os.WriteFile(h.path(half, "input.tar"), []byte("x"), 0600)

	h = open(t, dir, ends("0"))
	if exists(h.path(half)) {
		t.Error("half a job was kept")
	}
	if j := h.jobs[a.ID]; !j.Again || j.Started != 0 || j.Ended != 0 {
		t.Fatalf("%+v", j.Job)
	}
	again := h
	again.run = hangs
	stopIt(again)
	h = open(t, dir, ends("0"))
	if j := h.jobs[a.ID]; j.Exit != 125 || j.Ended == 0 || exists(h.path(a.ID, "input.tar")) {
		t.Fatalf("a third start: %+v", j.Job)
	}

	b := put(t, h, "checks")
	h = open(t, dir, ends("0")) // it waited, so this is no second start
	work(t, h)
	wait(t, h.jobs[b.ID])
	if j := onDisk(t, h, b.ID); j.Outcome != "finished" || j.Again {
		t.Fatalf("%+v", j)
	}
}

func TestRetention(t *testing.T) {
	h := open(t, t.TempDir(), nil)
	ended := func(age time.Duration, size int64) *entry {
		j := put(t, h, "checks")
		j.Ended = time.Now().Add(-age).Unix()
		os.Remove(h.path(j.ID, "input.tar"))
		os.WriteFile(h.path(j.ID, "out"), nil, 0600)
		os.Truncate(h.path(j.ID, "out"), size) // takes no room
		return j
	}
	old, big, mid, fresh := ended(KeepFor+time.Hour, 1), ended(3*time.Hour, 2<<30), ended(2*time.Hour, 2<<30), ended(time.Hour, 2<<30)
	waits := put(t, h, "checks")
	waits.Queued -= int64(2 * KeepFor / time.Second)
	h.tidy()
	for j, want := range map[*entry]bool{old: false, big: false, mid: true, fresh: true, waits: true} {
		if exists(h.path(j.ID)) != want || (h.jobs[j.ID] != nil) != want {
			t.Errorf("%s: not %t", j.ID, want)
		}
	}
}

// The hub looks at an id itself, whoever asks.
func TestBadID(t *testing.T) {
	h := open(t, t.TempDir(), nil)
	for _, path := range []string{"/jobs/..%2Fx/wait", "/jobs/..%2Fx/log", "/jobs/%2E%2E/log", "/jobs/x/log"} {
		w := httptest.NewRecorder()
		h.handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
}

// What the command on homelab says, over a real socket.
func TestAsk(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "hub") // a socket's path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir) // Serve cleans up runq's folder there
	ask := func(in io.Reader, args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		code := Ask(dir, args, in, &out, &errs)
		return code, out.String(), errs.String()
	}
	if code, _, _ := ask(nil, "jobs"); code != NoHub {
		t.Fatal(code)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error)
	go func() { served <- Serve(ctx, dir) }()
	defer func() { stop(); <-served }()
	for range 100 {
		if exists(socket(dir)) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fi, err := os.Stat(socket(dir)); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal(fi, err)
	}
	if Serve(ctx, dir) == nil {
		t.Error("two hubs at once")
	}
	for _, id := range []string{"../x", "", "..", "0123456789a-012/", "0123456789A-0123", "0123456789a-0123/../x"} {
		for _, verb := range []string{"wait", "log", "cancel"} {
			if code, out, _ := ask(nil, verb, id); code != Refused || out != "" {
				t.Errorf("%s %q: %d", verb, id, code)
			}
		}
	}
	if code, _, _ := ask(nil, "wait", newID()); code != NoJob {
		t.Error("unknown job:", code)
	}
	if code, _, errs := ask(Pack(Order{Repo: "checks", Limit: 60}, strings.NewReader("cut"), 6), "send"); code != Refused || !strings.Contains(errs, "whole") {
		t.Error("half a job was taken:", code, errs)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "jobs")); len(left) != 0 {
		t.Error("something was left of it")
	}
}
