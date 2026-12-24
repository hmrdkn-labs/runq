package hub

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"

	"github.com/hmrdkn-labs/runq/internal/away/server"
)

// How the command on homelab ends when it did not work.
const (
	NoJob   = 1  // there is no such job, or it has ended
	Refused = 2  // this can never work
	NoHub   = 75 // the hub does not run, or stopped in the middle
)

func socket(dir string) string { return filepath.Join(dir, "hub.sock") }

// Serve runs the hub in dir until ctx ends. Only its own user can reach the socket.
func Serve(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errors.New("the hub runs already")
	}
	h, err := Open(dir)
	if err != nil {
		return err
	}
	os.Remove(socket(dir))
	l, err := net.Listen("unix", socket(dir))
	if err != nil {
		return err
	}
	if err = os.Chmod(socket(dir), 0600); err != nil {
		return err
	}
	s := http.Server{Handler: h.handler(), ErrorLog: log.New(io.Discard, "", 0)}
	defer s.Close()
	go s.Serve(l)
	log.Print("the hub runs")
	go server.Clean()
	h.Work(ctx)
	return nil
}

func (h *Hub) handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /jobs", func(w http.ResponseWriter, r *http.Request) {
		id, err := h.Add(r.Body)
		switch {
		case err == errStore:
			http.Error(w, err.Error(), http.StatusInsufficientStorage)
		case err != nil:
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			fmt.Fprintln(w, id)
		}
	})
	m.HandleFunc("GET /jobs", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(h.State()) })
	job := func(pattern string, do func(http.ResponseWriter, *http.Request, *entry)) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if !Valid(id) {
				http.Error(w, "that is no job's id", http.StatusBadRequest)
				return
			}
			h.mu.Lock()
			j := h.jobs[id]
			h.mu.Unlock()
			if j == nil {
				http.Error(w, "there is no job "+id, http.StatusNotFound)
				return
			}
			do(w, r, j)
		})
	}
	job("GET /jobs/{id}/wait", func(w http.ResponseWriter, r *http.Request, j *entry) {
		select {
		case <-j.done:
			h.send(w, j, "out", "err", "files")
		case <-r.Context().Done():
		}
	})
	job("GET /jobs/{id}/log", func(w http.ResponseWriter, r *http.Request, j *entry) { h.send(w, j, "out", "err") })
	job("DELETE /jobs/{id}", func(w http.ResponseWriter, r *http.Request, j *entry) {
		if !h.Cancel(j) {
			http.Error(w, "it had ended already", http.StatusConflict)
		}
	})
	return m
}

// send writes an archive with job.json as "job" and the named files, as far as they are there now.
func (h *Hub) send(w io.Writer, j *entry, names ...string) {
	h.mu.Lock()
	about, _ := json.Marshal(j.Job)
	h.mu.Unlock()
	t := tar.NewWriter(w)
	err := t.WriteHeader(&tar.Header{Name: "job", Mode: 0600, Size: int64(len(about))})
	if err == nil {
		_, err = t.Write(about)
	}
	for _, name := range names {
		if err == nil {
			err = add(t, h.path(j.ID, name), name)
		}
	}
	if err = errors.Join(err, t.Close()); err != nil {
		panic(http.ErrAbortHandler) // the other side must not take it for whole
	}
}
func add(t *tar.Writer, path, name string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err = t.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: fi.Size()}); err != nil {
		return err
	}
	_, err = io.CopyN(t, f, fi.Size()) // it may grow meanwhile
	return err
}

// Ask is one question to the hub on this machine: send, wait, log, cancel or jobs. The answer goes to
// out, and the exit code tells whether it is whole.
func Ask(dir string, args []string, in io.Reader, out, errs io.Writer) int {
	say := func(code int, what string) int { fmt.Fprintln(errs, "runq-hub: "+what); return code }
	method, path, body := "GET", "/jobs", io.Reader(nil)
	switch verb := args[0]; {
	case len(args) == 1 && verb == "jobs":
	case len(args) == 1 && verb == "send":
		method, body = "POST", in
	case len(args) == 2 && !Valid(args[1]):
		return say(Refused, "that is no job's id")
	case len(args) == 2 && (verb == "wait" || verb == "log"):
		path += "/" + args[1] + "/" + verb
	case len(args) == 2 && verb == "cancel":
		method, path = "DELETE", path+"/"+args[1]
	default:
		return say(Refused, "usage: runq-hub serve | send | jobs | wait <id> | log <id> | cancel <id>")
	}
	r, err := http.NewRequest(method, "http://hub"+path, body)
	if err != nil {
		return say(Refused, "that is no question for the hub")
	}
	c := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket(dir))
	}}}
	a, err := c.Do(r)
	if err != nil {
		return say(NoHub, "the hub does not answer")
	}
	defer a.Body.Close()
	if a.StatusCode != http.StatusOK {
		why, _ := io.ReadAll(a.Body)
		code := NoJob
		switch a.StatusCode {
		case http.StatusBadRequest:
			code = Refused
		case http.StatusInsufficientStorage:
			code = NoHub
		}
		errs.Write(append([]byte("runq-hub: "), why...))
		return code
	}
	if _, err = io.Copy(out, a.Body); err != nil {
		return say(NoHub, "the hub stopped in the middle")
	}
	return 0
}
