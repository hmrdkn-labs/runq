// Package server runs one sealed job in a throwaway VM on a server: over ssh from this Mac, or on
// the server itself, where the hub does it.
package server

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Server is where jobs run. Without an address it is this machine.
type Server struct{ Name, address string }

// Both answer to the user runq, who can start VMs and nothing else. Tailscale checks this Mac, so
// there is no key.
var (
	Workstation = Server{"workstation", "runq@workstation.example.ts.net"} // fast, but a gaming PC
	Homelab     = Server{"homelab", "runq@homelab.example.ts.net"}         // always free, three times slower
	Here        = Server{Name: "homelab"}                                  // for the hub, which runs there
)

// Bun is the version in the image.
const Bun = "1.4.4"

//go:embed remote.sh
var remote string

// Job is what a server must know of one, beside its sealed files.
type Job struct {
	Project string
	Image   string
	Memory  int // MB
	Limit   time.Duration
	Others  bool // a job of another project waits for a place
	Spare   bool // it takes long, so it never takes the last place
}

// A server says no for one of these reasons. The first and the last may pass by themselves.
type (
	Busy   string // in use, full, or it does not answer
	Broken string // the job could not be started or finished there
	Full   string // only our own jobs are in the way
)

func (e Full) Error() string   { return string(e) }
func (e Busy) Error() string   { return string(e) }
func (e Broken) Error() string { return string(e) }

// ErrLimit: the job ran for its whole time limit.
var ErrLimit = errors.New("it passed its time limit there")

// Ready asks whether a job would get a place now, which costs less than to send it and be refused.
func (s Server) Ready(ctx context.Context, j Job) error {
	var errs Capped
	ask := s.script(ctx, "ready", j.Project, j.keep())
	ask.Stderr = &errs
	if err := ask.Run(); err != nil {
		return reason(err, errs.String())
	}
	return nil
}

// Run sends the sealed job, runs it and writes the archive it ends with to out. placed is told the
// job's folder on the server.
func (s Server) Run(ctx context.Context, j Job, sealed *os.File, out io.Writer, placed func(folder string)) error {
	if _, err := sealed.Seek(0, io.SeekStart); err != nil {
		return Broken(err.Error())
	}
	var folder, errs Capped
	sending := ctx
	if s.address == "" { // a quick copy, whose folder must be known to be removed
		sending = context.WithoutCancel(ctx)
	}
	send := s.script(sending, "send")
	send.Stdin, send.Stdout, send.Stderr = sealed, &folder, &errs
	if err := send.Run(); err != nil {
		return reason(err, errs.String())
	}
	dir := strings.TrimSpace(folder.String())
	placed(dir)
	errs.Reset()

	run := s.script(ctx, "run", dir, j.Image, Bun, strconv.Itoa(j.Memory), strconv.Itoa(int(j.Limit.Seconds())), j.Project, j.keep())
	run.Stdout, run.Stderr = out, &errs
	if err := alive(run); err != nil {
		return reason(err, errs.String())
	}
	return nil
}

// keep says for whom the last place of a server is left.
func (j Job) keep() string {
	switch {
	case j.Spare:
		return "always"
	case j.Others:
		return "others"
	}
	return ""
}

// alive runs a command and gives it signs of life. The server stops the job when they stop, also when
// the connection only looks alive.
func alive(run *exec.Cmd) error {
	in, err := run.StdinPipe()
	if err != nil {
		return err
	}
	if err = run.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer in.Close()
		for {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Second):
				if _, err := in.Write([]byte("\n")); err != nil {
					return
				}
			}
		}
	}()
	defer close(done)
	return run.Wait()
}

// Capped keeps what a server sends, up to a little more than remote.sh lets a job write.
type Capped struct{ bytes.Buffer }

func (c *Capped) Write(b []byte) (int, error) {
	if c.Len()+len(b) > 600<<20 {
		return 0, errors.New("too much output")
	}
	return c.Buffer.Write(b)
}

// ReadFrom would be used instead of Write, without the limit.
func (c *Capped) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{c}, r)
}

func (s Server) script(ctx context.Context, args ...string) *exec.Cmd {
	if s.address == "" {
		cmd := exec.CommandContext(ctx, "bash", append([]string{"-c", remote, "runq-away"}, args...)...)
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 5 * time.Second
		return cmd
	}
	words := []string{"bash", "-c", quote(remote), "runq-away"}
	for _, a := range args {
		words = append(words, quote(a))
	}
	return s.SSH(ctx, words...)
}

// SSH runs a command on the server, whose shell reads the words.
func (s Server) SSH(ctx context.Context, words ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=4", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3", s.address, strings.Join(words, " "))
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func reason(err error, said string) error {
	_, why, told := strings.Cut(said, "runq-away: ")
	why, _, _ = strings.Cut(why, "\n")
	var e *exec.ExitError
	if errors.As(err, &e) {
		switch code := e.ExitCode(); {
		case code == 124 && told:
			return ErrLimit
		case code == 75 && told:
			return Busy(why)
		case code == 77 && told:
			return Full(why)
		case told:
			return Broken(why)
		case code == 255:
			return Busy("it does not answer")
		case code > 0: // a full disk, for one: it may never pass, so it must not be tried for ever
			return Broken("its script ended without a reason")
		}
	}
	return Busy("the connection was lost")
}

// unit is the name remote.sh gives the job's VM.
func unit(folder string) string {
	return "runq-away-" + strings.ReplaceAll(filepath.Base(folder), ".", "")
}

// Peak is the most memory that the VM of a job on this machine has used, in MB, or 0.
func Peak(folder string) int64 {
	user := os.Getuid()
	b, _ := os.ReadFile(fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/app.slice/%s.scope/memory.peak", user, user, unit(folder)))
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n >> 20
}

// Clean removes what no job on this machine uses any more.
func Clean() { exec.Command("bash", "-c", remote, "runq-away", "clean").Run() }

// Sweep removes what a job on this machine may have left when its script was killed outright.
func Sweep(folder string) {
	if ok, _ := filepath.Match("run.*", filepath.Base(folder)); !ok {
		return
	}
	exec.Command("systemctl", "--user", "kill", "-s", "KILL", unit(folder)+".scope", unit(folder)+"-packages.scope").Run()
	os.RemoveAll(folder)
}
