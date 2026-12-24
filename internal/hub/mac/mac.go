// Package mac is the hub as seen from this Mac: it sends jobs to homelab and fetches their results.
package mac

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hmrdkn-labs/runq/internal/away"
	"github.com/hmrdkn-labs/runq/internal/away/server"
	"github.com/hmrdkn-labs/runq/internal/hub"
)

// Refusal is a job that will not be sent, or an id that cannot be one.
type Refusal struct{ error }

// Gone: the hub knows no such job, or it cannot be cancelled any more.
type Gone struct{ error }

const program = ".local/share/runq-hub/runq-hub" // from runq's home folder on homelab

// ask runs one verb on homelab. Its input stays open until the answer is there: that is how the
// other side knows that this one still waits.
func ask(ctx context.Context, in io.Reader, words ...string) ([]byte, error) {
	var out server.Capped
	var errs bytes.Buffer
	cmd := server.Homelab.SSH(ctx, append([]string{program}, words...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, &out, &errs
	if in == nil {
		open, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		defer open.Close()
	}
	err := cmd.Run()
	if err == nil {
		return out.Bytes(), nil
	}
	_, why, told := strings.Cut(errs.String(), "runq-hub: ")
	why, _, _ = strings.Cut(why, "\n")
	var e *exec.ExitError
	switch {
	case !errors.As(err, &e):
		return nil, err
	case told && e.ExitCode() == hub.Refused:
		return nil, Refusal{errors.New(why)}
	case told && e.ExitCode() == hub.NoJob:
		return nil, Gone{errors.New(why)}
	case told:
		return nil, errors.New(why)
	case e.ExitCode() == 127:
		return nil, errors.New("the hub is not installed on homelab")
	}
	return nil, errors.New("homelab does not answer")
}

// sent is where a job came from. It stays on this Mac.
type sent struct {
	Root   string   `json:"root"`
	Bring  []string `json:"bring"`
	Commit string   `json:"commit"`
	Branch string   `json:"branch"`
	Thread string   `json:"thread,omitempty"` // the T3 thread that sent it
	Told   bool     `json:"told,omitempty"`   // that thread knows its result
}

func git(ctx context.Context, root string, args ...string) string {
	out, _ := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...).Output()
	return strings.TrimSpace(string(out))
}

func branch(ctx context.Context, root string) string {
	return git(ctx, root, "rev-parse", "--abbrev-ref", "HEAD")
}

// same tells whether the checkout is still what was sent, or has gone on from there.
func (s sent) same(ctx context.Context) bool {
	return s.Commit != "" && branch(ctx, s.Root) == s.Branch && git(ctx, s.Root, "merge-base", s.Commit, "HEAD") == s.Commit
}

func folder() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/share/runq/sent")
}

// Send seals the checkout, stores it on the hub and returns the job's id.
func Send(ctx context.Context, j away.Job, class string) (string, error) {
	sealed, err := j.Seal(ctx)
	if err != nil {
		return "", Refusal{err}
	}
	defer sealed.Close()
	size, err := sealed.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = sealed.Seek(0, io.SeekStart)
	}
	if err != nil {
		return "", err
	}
	from := sent{Root: j.Root, Bring: j.Bring, Commit: git(ctx, j.Root, "rev-parse", "HEAD"), Branch: branch(ctx, j.Root), Thread: os.Getenv("T3CODE_THREAD_ID")}
	o := hub.Order{
		Repo: j.Project, Commit: from.Commit, Changed: git(ctx, j.Root, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal", "--", ".") != "",
		Command: filepath.Base(j.Argv[0]), Class: class, Image: j.Image, Memory: j.Memory, Limit: int64(j.Limit.Seconds()), Spare: away.Long(j.Project),
	}
	b, err := ask(ctx, hub.Pack(o, sealed, size), "send")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if !hub.Valid(id) {
		return "", errors.New("the hub gave no id")
	}
	return id, remember(id, from)
}

func remember(id string, s sent) error {
	if err := os.MkdirAll(folder(), 0700); err != nil {
		return err
	}
	old, _ := os.ReadDir(folder())
	for _, f := range old {
		if fi, err := f.Info(); err == nil && time.Since(fi.ModTime()) > hub.KeepFor {
			os.Remove(filepath.Join(folder(), f.Name()))
		}
	}
	b, _ := json.Marshal(s)
	path := filepath.Join(folder(), id+".json")
	if err := os.WriteFile(path+".new", b, 0600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func recall(id string) (s sent, err error) {
	b, err := os.ReadFile(filepath.Join(folder(), id+".json"))
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	return s, err
}

// pause is the time between two tries to reach the hub.
var pause = 5 * time.Second

// Wait returns the job when it has ended, and connects again as often as needed. It prints the job's
// output and brings its files back to where it was sent from.
func Wait(ctx context.Context, id string, stdout, stderr io.Writer) (hub.Job, error) {
	said := false
	for {
		j, parts, err := fetch(ctx, "wait", id)
		var no Refusal
		var gone Gone
		switch {
		case ctx.Err() != nil:
			return j, ctx.Err()
		case errors.As(err, &no) || errors.As(err, &gone):
			return j, err
		case err == nil:
			err = back(ctx, id, parts["files"]) // first, so that a closed output cannot keep them away
			if e := show(parts, stdout, stderr); e != nil {
				return j, errors.Join(err, e)
			}
			told(id)
			return j, err
		}
		if !said {
			fmt.Fprintf(stderr, "runq: %v; trying again until it does\n", err)
			said = true
		}
		select {
		case <-ctx.Done():
			return j, ctx.Err()
		case <-time.After(pause):
		}
	}
}

// Log prints what the job has written so far.
func Log(ctx context.Context, id string, stdout, stderr io.Writer) (hub.Job, error) {
	j, parts, err := fetch(ctx, "log", id)
	if err == nil {
		err = show(parts, stdout, stderr)
	}
	return j, err
}

// show prints what a job wrote. An output that is not whole must not look like one.
func show(parts map[string][]byte, stdout, stderr io.Writer) error {
	_, err := stdout.Write(parts["out"])
	if _, e := stderr.Write(parts["err"]); err == nil {
		err = e
	}
	if err != nil {
		return fmt.Errorf("its output could not be printed whole: %w", err)
	}
	return nil
}

func fetch(ctx context.Context, verb, id string) (j hub.Job, parts map[string][]byte, err error) {
	if !hub.Valid(id) {
		return j, nil, Refusal{fmt.Errorf("%q is no job's id", id)}
	}
	b, err := ask(ctx, nil, verb, id)
	if err != nil {
		return j, nil, err
	}
	if parts, err = away.Parts(bytes.NewReader(b)); err == nil {
		err = json.Unmarshal(parts["job"], &j)
	}
	return j, parts, err
}

func back(ctx context.Context, id string, files []byte) error {
	if len(files) == 0 {
		return nil
	}
	s, err := recall(id)
	if err != nil {
		return errors.New("its files could not be brought back: this Mac does not know where it was sent from")
	}
	if !s.same(ctx) {
		kept := filepath.Join(folder(), id+".files.tar")
		if err = os.WriteFile(kept, files, 0600); err != nil {
			return fmt.Errorf("its files could not be brought back: %w", err)
		}
		return fmt.Errorf("%s has another branch or commit now, so the job's files are in %s", s.Root, kept)
	}
	if err = away.Bring(s.Root, s.Bring, files); err != nil {
		return fmt.Errorf("its files could not be brought back: %w", err)
	}
	return nil
}

func Cancel(ctx context.Context, id string) error {
	if !hub.Valid(id) {
		return Refusal{fmt.Errorf("%q is no job's id", id)}
	}
	_, err := ask(ctx, nil, "cancel", id)
	return err
}

func Jobs(ctx context.Context) (s hub.State, err error) {
	b, err := ask(ctx, nil, "jobs")
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	return s, err
}
