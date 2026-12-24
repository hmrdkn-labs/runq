package server

import (
	"archive/tar"
	"context"
	"crypto/rand"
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
	"sync"
	"syscall"
	"time"
)

// This file is the workstation's side of the one key that homelab has: the program that runs whatever
// that key asks for. It trusts nothing it is told. It knows three requests, chooses every name itself,
// opens no file it was sent, and runs its own copy of remote.sh.

// What homelab may store and start.
const (
	mostJob, mostPackages = 2 << 30, 4 << 30 // bytes
	mostStored            = 6 << 30          // all packages from homelab together
	mostFolders           = 6                // jobs, running or not
	keepFree              = 10 << 30
	MostMemory            = 6000 // MB, what a browser job asks for
	MostTime              = 2 * time.Hour
	piece                 = 1 << 20 // of the output while a job runs
)

// storeTime is how long storing may take.
var storeTime = 10 * time.Minute

// Go's $ is the end of the text, also with a line break before it.
var (
	storeJob      = regexp.MustCompile(`^store job ([1-9][0-9]{0,9}) ([a-z0-9-]{1,40}) (-|others|always)$`)
	storePackages = regexp.MustCompile(`^store packages ([0-9a-f]{16}) ([1-9][0-9]{0,9})$`)
	start         = regexp.MustCompile(`^start (run\.hub[0-9a-f]{12}) ([0-9a-f]{16}) ([0-9a-f]{16}|none) ([1-9][0-9]{0,3}) ([1-9][0-9]{0,3}) ([a-z0-9-]{1,40}) (-|others|always)$`)
	remove        = regexp.MustCompile(`^delete (run\.hub[0-9a-f]{12})$`)
)

type gate struct {
	base     string
	in       *os.File
	out, err io.Writer
}

// Gate answers one request and returns the exit code, as remote.sh does.
func Gate(home, request string, in *os.File, out, errs io.Writer) int {
	g := gate{filepath.Join(home, ".cache/runq-away"), in, out, errs}
	number := func(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
	if m := storeJob.FindStringSubmatch(request); m != nil && number(m[1]) <= mostJob {
		return g.within(storeTime, func() int { return g.storeJob(number(m[1]), m[2], m[3]) })
	}
	if m := storePackages.FindStringSubmatch(request); m != nil && number(m[2]) <= mostPackages {
		return g.within(storeTime, func() int { return g.storePackages(m[1], number(m[2])) })
	}
	if m := start.FindStringSubmatch(request); m != nil && number(m[4]) <= MostMemory && time.Duration(number(m[5]))*time.Second <= MostTime {
		// remote.sh ends the job in time. This ends a caller who does not read its result.
		return g.within(time.Duration(number(m[5]))*time.Second+15*time.Minute, func() int { return g.start(m[1], m[2], m[3], m[4], m[5], m[6], m[7]) })
	}
	if m := remove.FindStringSubmatch(request); m != nil {
		return g.remove(m[1])
	}
	return g.no(76, "the gate does not do that")
}

// within ends the whole program when a request takes too long, whatever it waits for. The locks go with
// it, and remote.sh removes what is left of a job.
func (g gate) within(most time.Duration, do func() int) int {
	defer time.AfterFunc(most, func() { os.Exit(g.no(75, "it took too long")) }).Stop()
	return do()
}

func (g gate) no(code int, why string) int {
	fmt.Fprintln(g.err, "runq-away: "+why)
	return code
}

// script is this program's own copy of remote.sh, with nothing of the caller's environment.
func (g gate) script(args ...string) *exec.Cmd {
	cmd := Server{}.script(context.Background(), args...)
	cmd.Cancel, cmd.WaitDelay = nil, 0
	cmd.Env = []string{"HOME=" + filepath.Dir(filepath.Dir(g.base)), "PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid())}
	cmd.Stderr = g.err
	return cmd
}

func (g gate) run(cmd *exec.Cmd) int {
	err := cmd.Run()
	var e *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &e) && e.ExitCode() > 0:
		return e.ExitCode()
	}
	return g.no(75, "its script was stopped")
}

func dash(s string) string { return strings.TrimPrefix(s, "-") }

// storeJob stores a job in a new folder and prints its name.
func (g gate) storeJob(size int64, project, keep string) int {
	if code := g.run(g.script("ready", project, dash(keep))); code != 0 {
		return code
	}
	lock, err := g.lock()
	if err != nil {
		return g.no(76, "the gate cannot write")
	}
	defer lock.Close()
	if there, _ := filepath.Glob(filepath.Join(g.base, "run.hub*")); len(there) >= mostFolders {
		return g.no(77, "too many jobs from homelab are there")
	}
	if !g.room(size) {
		return g.no(75, "it has under 10 GB of disk free")
	}
	b := make([]byte, 6)
	rand.Read(b)
	name := fmt.Sprintf("run.hub%x", b)
	dir := filepath.Join(g.base, name)
	if os.Mkdir(dir, 0700) != nil {
		return g.no(76, "the gate cannot write")
	}
	held, err := os.Open(dir) // the lock by which remote.sh knows that a folder is in use
	if err == nil {
		defer held.Close()
		err = syscall.Flock(int(held.Fd()), syscall.LOCK_EX)
	}
	if err == nil {
		err = g.take(filepath.Join(dir, "input.tar"), size)
	}
	if err != nil {
		os.RemoveAll(dir)
		return g.no(75, "the copy failed")
	}
	fmt.Fprintln(g.out, name)
	return 0
}

// storePackages stores a disk with packages, unless one of that name is there. It is kept apart from
// those that remote.sh makes for jobs of the Mac, which so never use one from homelab.
func (g gate) storePackages(name string, size int64) int {
	if code := g.run(g.script("free")); code != 0 {
		return code
	}
	folder := filepath.Join(g.base, "hub-packages")
	os.Mkdir(folder, 0700)
	lock, err := g.lock()
	if err != nil {
		return g.no(76, "the gate cannot write")
	}
	defer lock.Close()
	path := filepath.Join(folder, name+".ext4")
	if now := time.Now(); os.Chtimes(path, now, now) == nil {
		return 0
	}
	part := filepath.Join(folder, "part")
	os.Remove(part)
	g.evict(folder, mostStored-size)
	if !g.room(size) {
		return g.no(75, "it has under 10 GB of disk free")
	}
	if err = g.take(part, size); err == nil {
		err = os.Rename(part, path)
	}
	if err != nil {
		os.Remove(part)
		return g.no(75, "the copy failed")
	}
	return 0
}

// evict drops the packages used longest ago until the rest is at most this large.
func (g gate) evict(folder string, most int64) {
	files, _ := os.ReadDir(folder)
	kept := []os.FileInfo{}
	for _, f := range files {
		if fi, err := f.Info(); err == nil {
			kept = append(kept, fi)
		}
	}
	slices.SortFunc(kept, func(a, b os.FileInfo) int { return b.ModTime().Compare(a.ModTime()) })
	total := int64(0)
	for _, fi := range kept {
		if total += fi.Size(); total > most {
			os.Remove(filepath.Join(folder, fi.Name()))
		}
	}
}

// lock lets one request at a time store something, so that each sees what the one before took.
func (g gate) lock() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(g.base, "gate.lock"), os.O_WRONLY|os.O_CREATE, 0600)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	return f, err
}

func (g gate) room(size int64) bool {
	var fs syscall.Statfs_t
	return syscall.Statfs(g.base, &fs) == nil && int64(fs.Bavail)*int64(fs.Bsize)-size >= keepFree
}

// take writes exactly this many bytes to a new file. Empty stretches take no room.
func (g gate) take(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, empty := make([]byte, 64<<10), make([]byte, 64<<10)
	for at := int64(0); at < size; {
		n, err := io.ReadFull(g.in, b[:min(int64(len(b)), size-at)])
		if err != nil {
			return err
		}
		if string(b[:n]) != string(empty[:n]) {
			if _, err = f.WriteAt(b[:n], at); err != nil {
				return err
			}
		}
		at += int64(n)
	}
	if err = f.Truncate(size); err != nil {
		return err
	}
	return f.Close()
}

func (g gate) remove(name string) int {
	dir := filepath.Join(g.base, name)
	held, err := os.Open(dir)
	if err != nil {
		return 0
	}
	defer held.Close()
	if syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return g.no(76, "that job runs; close its connection to stop it")
	}
	if os.RemoveAll(dir) != nil {
		return g.no(76, "it could not be deleted")
	}
	return 0
}

// start runs a stored job. What it writes meanwhile goes out in pieces before the archive that
// remote.sh ends with, as one archive.
func (g gate) start(name, image, packages, memory, limit, project, keep string) int {
	dir := filepath.Join(g.base, name)
	if fi, err := os.Lstat(filepath.Join(dir, "input.tar")); err != nil || !fi.Mode().IsRegular() {
		return g.no(75, "that job is not there")
	}
	cmd := g.script("run", dir, image, Bun, memory, limit, project, dash(keep), packages)
	cmd.Stdin = g.in // itself, so that the script sees when homelab is gone
	l := live{dir: dir, tar: tar.NewWriter(g.out), done: make(chan struct{})}
	cmd.Stdout = &last{live: &l, out: g.out}
	l.Go(l.follow)
	code := g.run(cmd)
	l.end()
	return code
}

// live sends pieces of a job's output, its beginning and its use of memory.
type live struct {
	sync.WaitGroup
	once sync.Once
	dir  string
	tar  *tar.Writer
	done chan struct{}
}

func (l *live) follow() {
	names := []string{"out", "err"}
	files, at := make([]*os.File, 2), make([]int64, 2)
	started, peak, b := false, int64(0), make([]byte, piece)
	for ended := false; !ended; {
		select {
		case <-l.done:
			ended = true
		case <-time.After(time.Second):
		}
		if !started {
			if _, err := os.Stat(filepath.Join(l.dir, "result/exit")); err != nil { // the last file the VM opens
				continue
			}
			started = true
			l.send("started", nil)
			for i, name := range names {
				if f, err := os.Open(filepath.Join(l.dir, "result", name)); err == nil {
					files[i] = f
					defer f.Close()
				}
			}
		}
		for i, f := range files {
			if f == nil {
				continue
			}
			if n, _ := f.ReadAt(b, at[i]); n > 0 && !ended { // the archive has all of it
				l.send("live-"+names[i], b[:n])
				at[i] += int64(n)
			}
		}
		if now := Peak(l.dir); now > peak {
			peak = now
			l.send("peak", []byte(strconv.FormatInt(peak, 10)))
		}
	}
}

func (l *live) send(name string, b []byte) {
	if l.tar.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(b))}) == nil {
		l.tar.Write(b)
		l.tar.Flush()
	}
}

func (l *live) end() { l.once.Do(func() { close(l.done) }); l.Wait() }

// last is where remote.sh writes its archive: after the last piece.
type last struct {
	live *live
	out  io.Writer
}

func (l *last) Write(b []byte) (int, error) { l.live.end(); return l.out.Write(b) }
