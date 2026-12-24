// Package hub keeps jobs on homelab, runs them there one after another in throwaway VMs, and keeps
// their results, so the Mac that sent them may sleep. A job is a folder: job.json, the sealed input
// until the job ends, out, err and files. After a stop the hub goes on from those folders.
package hub

import (
	"archive/tar"
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hmrdkn-labs/runq/internal/away/server"
)

// Order is what the Mac says about a job. Like Job it never holds arguments or variables: those are
// in the sealed input only.
type Order struct {
	Repo    string `json:"repo"`
	Commit  string `json:"commit"`
	Changed bool   `json:"changed"` // it had work that was not committed
	Command string `json:"command"` // the program's name only
	Class   string `json:"class"`
	Image   string `json:"image"`
	Memory  int    `json:"memory_mb"`
	Limit   int64  `json:"limit_s"`
	Spare   bool   `json:"spare,omitempty"` // its jobs take long and leave the last place free
}

// Job is job.json. Times are Unix seconds.
type Job struct {
	ID string `json:"id"`
	Order
	Server    string `json:"server"`
	Queued    int64  `json:"queued_at"`
	Started   int64  `json:"started_at,omitempty"`
	Ended     int64  `json:"ended_at,omitempty"`
	PeakMB    int64  `json:"peak_mb,omitempty"` // of its whole VM
	Outcome   string `json:"outcome,omitempty"`
	Exit      int    `json:"exit_code"`
	Why       string `json:"why,omitempty"`       // it waits, or did not end by itself
	Again     bool   `json:"again,omitempty"`     // it was started again after the hub had stopped
	Cancelled bool   `json:"cancelled,omitempty"` // asked for, maybe not done yet
	Folder    string `json:"folder,omitempty"`    // where remote.sh runs it
}

type State struct {
	Running []Job  `json:"running"`
	Waiting []Job  `json:"waiting"`        // in the order they will start
	Recent  []Job  `json:"recent"`         // newest first
	Away    string `json:"away,omitempty"` // why the workstation did not take the job that asked last
}

// Results stay this long, and are at most this much together.
const KeepFor, keepBytes = 14 * 24 * time.Hour, 5 << 30

type entry struct {
	Job
	cancel   context.CancelFunc // while it is on the server or tries to be
	failures int
	done     chan struct{} // closed when it has ended
}

type Hub struct {
	dir  string
	run  func(ctx context.Context, j server.Job, sealed *os.File, out io.Writer, placed func(string)) error
	fast func(ctx context.Context, j server.Job, sealed *os.File, out io.Writer, live server.Live) error // on the workstation
	poll time.Duration                                                                                   // between two tries while the server is full

	mu     sync.Mutex
	jobs   map[string]*entry
	paused time.Time
	away   string // why the workstation did not take the last job
}

var ids = regexp.MustCompile(`^[0-9a-f]{11}-[0-9a-f]{4}$`)

// Valid tells whether this can be the name of a job. It becomes the name of a folder.
func Valid(id string) bool { return ids.MatchString(id) }

func newID() string {
	b := make([]byte, 2)
	rand.Read(b)
	return fmt.Sprintf("%011x-%x", time.Now().UnixMilli(), b) // so that names sort by age
}

// Open reads the jobs back. One that ran when the hub stopped waits again, but only once.
func Open(dir string) (*Hub, error) {
	h := &Hub{dir: dir, run: server.Here.Run, fast: server.Through, poll: 15 * time.Second, jobs: map[string]*entry{}}
	if err := os.MkdirAll(h.path(""), 0700); err != nil {
		return nil, err
	}
	folders, err := os.ReadDir(h.path(""))
	if err != nil {
		return nil, err
	}
	for _, f := range folders {
		b, err := os.ReadFile(h.path(f.Name(), "job.json"))
		if errors.Is(err, os.ErrNotExist) { // it never came in whole
			os.RemoveAll(h.path(f.Name()))
			continue
		}
		j := &entry{done: make(chan struct{})}
		if err != nil || json.Unmarshal(b, &j.Job) != nil || !Valid(j.ID) || j.ID != f.Name() {
			log.Printf("%s cannot be read", f.Name())
			continue
		}
		h.jobs[j.ID] = j
		if j.Folder != "" {
			server.Sweep(j.Folder)
			j.Folder = ""
		}
		switch {
		case j.Ended != 0:
			os.Remove(h.path(j.ID, "input.tar"))
			close(j.done)
		case j.Cancelled:
			h.end(j, "cancelled", 130, "")
		case j.Started != 0 && j.Again:
			h.end(j, "not done there", 125, "the hub stopped twice while it ran")
		case j.Started != 0:
			j.Started, j.Again, j.Server = 0, true, server.Here.Name
			if err := h.save(j); err != nil {
				return nil, err
			}
			log.Printf("%s starts again", j.ID)
		}
	}
	h.tidy()
	return h, nil
}

func (h *Hub) path(names ...string) string {
	return filepath.Join(append([]string{h.dir, "jobs"}, names...)...)
}

func (h *Hub) save(j *entry) error {
	b, _ := json.Marshal(j.Job)
	return store(h.path(j.ID, "job.json"), strings.NewReader(string(b)))
}

// store replaces a file at once, and returns when it is on the disk.
func store(path string, r io.Reader) error {
	f, err := os.OpenFile(path+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// parcel is the first line of what the Mac sends. The input follows, and must be this long: a
// connection that is cut looks like an end.
type parcel struct {
	Order
	Size int64 `json:"size"`
}

// Pack puts the line before the sealed input.
func Pack(o Order, sealed io.Reader, size int64) io.Reader {
	line, _ := json.Marshal(parcel{o, size})
	return io.MultiReader(strings.NewReader(string(line)+"\n"), sealed)
}

// errStore: the hub is at fault, not the job.
var errStore = errors.New("the hub cannot store the job")

// Add stores a job. It has been accepted when its job.json is there.
func (h *Hub) Add(r io.Reader) (id string, err error) {
	in := bufio.NewReader(r)
	line, err := in.ReadBytes('\n')
	var p parcel
	if err != nil || json.Unmarshal(line, &p) != nil || p.Limit <= 0 || p.Size <= 0 {
		return "", errors.New("the job cannot be read")
	}
	j := &entry{Job: Job{ID: newID(), Order: p.Order, Server: server.Here.Name, Queued: time.Now().Unix()}, done: make(chan struct{})}
	if err = os.Mkdir(h.path(j.ID), 0700); err != nil {
		return "", errStore
	}
	defer func() {
		if err != nil {
			os.RemoveAll(h.path(j.ID))
		}
	}()
	size := counter{r: io.LimitReader(in, p.Size)}
	if err = store(h.path(j.ID, "input.tar"), &size); err != nil {
		return "", errStore
	}
	if size.n != p.Size {
		return "", errors.New("the job did not come in whole")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err = h.save(j); err != nil {
		return "", errStore
	}
	h.jobs[j.ID] = j
	log.Printf("%s waits", j.ID)
	return j.ID, nil
}

type counter struct {
	r io.Reader
	n int64
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	return n, err
}

// setting reads one line of the settings: "first shop chat" are the repos that go first,
// and with "also workstation" jobs go there when it has a place.
func (h *Hub) setting(name string) []string {
	b, _ := os.ReadFile(filepath.Join(h.dir, "settings"))
	for line := range strings.SplitSeq(string(b), "\n") {
		if words := strings.Fields(line); len(words) > 0 && words[0] == name {
			return words[1:]
		}
	}
	return nil
}

// waiting lists the jobs without a place in the order they will get one.
func (h *Hub) waiting() []*entry {
	list := []*entry{}
	for _, j := range h.jobs {
		if j.Ended == 0 && j.Started == 0 {
			list = append(list, j)
		}
	}
	if len(list) < 2 {
		return list
	}
	first := h.setting("first")
	rank := func(j *entry) int { // those named are equal
		if slices.Contains(first, j.Repo) {
			return 0
		}
		return 1
	}
	slices.SortFunc(list, func(a, b *entry) int {
		return cmp.Or(rank(a)-rank(b), cmp.Compare(a.Queued, b.Queued), strings.Compare(a.ID, b.ID))
	})
	return list
}

// Work starts jobs until ctx ends, and then waits for those that run to stop. Only one at a time
// looks for a place, so none passes another. How many run at once is up to the server.
func (h *Hub) Work(ctx context.Context) {
	var running sync.WaitGroup
	defer running.Wait()
	tidied := time.Now()
	for tick := time.NewTicker(min(h.poll, time.Second)); ; {
		h.mu.Lock()
		if time.Since(tidied) > time.Hour {
			h.tidy()
			go server.Clean()
			tidied = time.Now()
		}
		if time.Now().After(h.paused) {
			if list := h.waiting(); len(list) > 0 && !slices.ContainsFunc(list, func(j *entry) bool { return j.cancel != nil }) {
				j := list[0]
				var own context.Context
				own, j.cancel = context.WithCancel(ctx)
				running.Go(func() { h.try(ctx, own, j) })
			}
		}
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			tick.Stop()
			return
		case <-tick.C:
		}
	}
}

// try runs a job once. all ends when the hub stops, ctx also when the job is cancelled.
func (h *Hub) try(all, ctx context.Context, j *entry) {
	began := time.Now().Unix()
	for _, name := range []string{"out", "err", "files"} { // of a try before this one
		os.Remove(h.path(j.ID, name))
	}
	code, err := h.once(ctx, j)

	h.mu.Lock()
	defer h.mu.Unlock()
	j.cancel()
	j.cancel = nil
	if j.Folder != "" {
		server.Sweep(j.Folder)
		j.Folder = ""
	}
	if j.Started == 0 && err == nil {
		j.Started = began
	}
	_, broken := err.(server.Broken)
	switch {
	case j.Cancelled:
		h.end(j, "cancelled", 130, "")
	case err == nil && code == 0:
		h.end(j, "finished", 0, "")
	case err == nil:
		h.end(j, "failed", code, "")
	case all.Err() != nil: // job.json still says that it runs, so it starts again with the hub
	case err == server.ErrLimit:
		why := fmt.Sprintf("it passed its time limit of %s on %s", time.Duration(j.Limit)*time.Second, j.Server)
		if j.Server == server.Here.Name {
			why += ", which is 3 to 5 times slower than the Mac, so this is no failure of the job"
		}
		h.end(j, "not finished on "+j.Server, 124, why)
	default:
		// What follows a colon is the last line of a log, which may quote the job's files.
		why, _, detail := strings.Cut(err.Error(), ": ")
		if j.failures++; broken && j.failures == 3 {
			if detail {
				store(h.path(j.ID, "err"), strings.NewReader("runq: "+err.Error()+"\n"))
			}
			h.end(j, "not done there", 125, why)
			return
		}
		if !broken {
			j.failures = 0
		}
		j.Started, j.Why = 0, why
		if err := h.save(j); err != nil {
			log.Printf("%s: job.json cannot be written", j.ID)
		}
		h.paused = time.Now().Add(h.poll)
	}
}

func (h *Hub) once(ctx context.Context, j *entry) (int, error) {
	input, err := os.Open(h.path(j.ID, "input.tar"))
	if err != nil {
		return 0, server.Broken("its input is gone")
	}
	defer input.Close()
	result, err := os.CreateTemp(h.path(j.ID), "result-*")
	if err != nil {
		return 0, server.Broken("the hub cannot write")
	}
	defer result.Close()
	os.Remove(result.Name())

	h.mu.Lock()
	others := slices.ContainsFunc(h.waiting(), func(o *entry) bool { return o.Repo != j.Repo })
	h.mu.Unlock()
	there := server.Job{Project: j.Repo, Image: j.Image, Memory: j.Memory, Limit: time.Duration(j.Limit) * time.Second, Others: others, Spare: j.Spare}
	if slices.Contains(h.setting("also"), server.Workstation.Name) {
		err := h.fast(ctx, there, input, result, func(what string, b []byte) { h.live(j, what, b) })
		if err == nil {
			return h.keep(j.ID, result)
		}
		if err == server.ErrLimit || ctx.Err() != nil {
			return 0, err
		}
		if err = h.back(j, result, err); err != nil {
			return 0, server.Broken("the hub cannot write")
		}
	}
	watching, stop := context.WithCancel(ctx)
	defer stop()
	var watch sync.WaitGroup
	err = h.run(ctx, there, input, result, func(folder string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		j.Folder = folder
		h.save(j)
		watch.Go(func() { h.watch(watching, j, folder) })
	})
	stop()
	watch.Wait()
	if err != nil {
		return 0, err
	}
	return h.keep(j.ID, result)
}

// live notes what the workstation tells about a job that runs there.
func (h *Hub) live(j *entry, what string, b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch what {
	case "started":
		j.Server, j.Started, j.Why, h.away = server.Workstation.Name, time.Now().Unix(), "", ""
		h.save(j)
		log.Printf("%s runs on the workstation", j.ID)
	case "peak":
		n, _ := strconv.ParseInt(string(b), 10, 64)
		j.PeakMB = max(j.PeakMB, n)
	case "live-out", "live-err":
		if f, err := os.OpenFile(h.path(j.ID, strings.TrimPrefix(what, "live-")), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600); err == nil {
			f.Write(b)
			f.Close()
		}
	}
}

// back makes a job that the workstation did not do as it was before, for homelab.
func (h *Hub) back(j *entry, result *os.File, why error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	reason, _, _ := strings.Cut(why.Error(), ": ")
	if j.Started != 0 || reason != h.away {
		log.Printf("%s: not on the workstation: %s", j.ID, reason)
	}
	h.away = reason
	j.Server, j.Started, j.PeakMB = server.Here.Name, 0, 0
	for _, name := range []string{"out", "err"} {
		os.Remove(h.path(j.ID, name))
	}
	_, err := result.Seek(0, io.SeekStart)
	return errors.Join(err, result.Truncate(0), h.save(j))
}

// watch notes when the job got its place and how much memory it uses, and gives its output a second
// name, so that it can be read from the start and stays when the server removes the job's folder.
func (h *Hub) watch(ctx context.Context, j *entry, folder string) {
	there := func(name string) bool { _, err := os.Stat(filepath.Join(folder, name)); return err == nil }
	linked := false
	for tick := time.NewTicker(500 * time.Millisecond); ; {
		select {
		case <-ctx.Done():
			tick.Stop()
			return
		case <-tick.C:
		}
		machine := there("result/exit") // the last file the VM opens
		if machine && !linked {
			for _, name := range []string{"out", "err"} {
				os.Link(filepath.Join(folder, "result", name), h.path(j.ID, name))
			}
			linked = true
		}
		h.mu.Lock()
		if j.Started == 0 && (machine || there("install.log")) {
			j.Started, j.Why = time.Now().Unix(), ""
			h.save(j)
			log.Printf("%s runs", j.ID)
		}
		if machine {
			j.PeakMB = max(j.PeakMB, server.Peak(folder))
		}
		h.mu.Unlock()
	}
}

// keep takes the archive a job ends with apart, and returns the job's exit code.
func (h *Hub) keep(id string, result *os.File) (int, error) {
	if _, err := result.Seek(0, io.SeekStart); err != nil {
		return 0, server.Broken("its result was not complete")
	}
	for t := tar.NewReader(result); ; {
		part, err := t.Next()
		if err != nil {
			return 0, server.Broken("its result was not complete")
		}
		switch part.Name {
		case "out", "err", "files":
			if err = store(h.path(id, part.Name), t); err != nil {
				return 0, server.Broken("its result could not be stored")
			}
		case "exit": // the last one
			b, _ := io.ReadAll(io.LimitReader(t, 16))
			code, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				return 0, server.Broken("its result was not complete")
			}
			return code, nil
		}
	}
}

// end closes a job for good. The input goes at once, but not before job.json says that it is over.
func (h *Hub) end(j *entry, outcome string, code int, why string) {
	j.Outcome, j.Exit, j.Why, j.Ended = outcome, code, why, time.Now().Unix()
	err := h.save(j)
	os.Remove(h.path(j.ID, "input.tar"))
	if err != nil { // the disk may be full: now it has the room of the input
		if err = h.save(j); err != nil {
			log.Printf("%s: job.json cannot be written", j.ID)
		}
	}
	log.Printf("%s %s", j.ID, outcome)
	h.paused = time.Time{}
	close(j.done)
	h.tidy()
}

// tidy removes the oldest results that are too old or too much.
func (h *Hub) tidy() {
	ended := h.ended()
	total := int64(0)
	for _, j := range ended { // newest first
		files, _ := os.ReadDir(h.path(j.ID))
		for _, f := range files {
			if fi, err := f.Info(); err == nil {
				total += fi.Size()
			}
		}
		if total > keepBytes || time.Since(time.Unix(j.Ended, 0)) > KeepFor {
			os.RemoveAll(h.path(j.ID))
			delete(h.jobs, j.ID)
		}
	}
}

func (h *Hub) ended() []*entry {
	list := []*entry{}
	for _, j := range h.jobs {
		if j.Ended != 0 {
			list = append(list, j)
		}
	}
	slices.SortFunc(list, func(a, b *entry) int {
		return cmp.Or(cmp.Compare(b.Ended, a.Ended), strings.Compare(b.ID, a.ID))
	})
	return list
}

// Cancel stops a job and returns when it has ended. It is false for one that had ended before.
func (h *Hub) Cancel(j *entry) bool {
	h.mu.Lock()
	if j.Ended != 0 {
		defer h.mu.Unlock()
		return j.Cancelled
	}
	j.Cancelled = true
	if j.cancel == nil {
		h.end(j, "cancelled", 130, "")
	} else {
		h.save(j) // so that it does not start again when the hub stops now
		j.cancel()
	}
	h.mu.Unlock()
	<-j.done
	return true
}

func (h *Hub) State() State {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := State{Running: []Job{}, Waiting: []Job{}, Recent: []Job{}, Away: h.away}
	if !slices.Contains(h.setting("also"), server.Workstation.Name) {
		s.Away = "the hub does not use it"
	}
	for _, j := range h.jobs {
		if j.Started != 0 && j.Ended == 0 {
			s.Running = append(s.Running, j.Job)
		}
	}
	slices.SortFunc(s.Running, func(a, b Job) int { return cmp.Compare(a.Started, b.Started) })
	for _, j := range h.waiting() {
		s.Waiting = append(s.Waiting, j.Job)
	}
	ended := h.ended()
	for _, j := range ended[:min(20, len(ended))] {
		s.Recent = append(s.Recent, j.Job)
	}
	return s
}
