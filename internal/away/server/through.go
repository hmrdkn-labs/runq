package server

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// This file is homelab's side of the key: the hub runs a job on the workstation through its gate.

// ssh reaches the gate over the home network, with the one key that opens nothing else.
var ssh = func(ctx context.Context, request string) *exec.Cmd {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".ssh/")
	return exec.CommandContext(ctx, "ssh", "-F", "none", "-T", "-i", filepath.Join(dir, "runq-gate"), "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+filepath.Join(dir, "runq-gate.hosts"), "-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "ConnectTimeout=4", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3", "runq@192.0.2.9", request)
}

// Live is told what happens to a job while it runs: "started", "live-out" and "live-err" with a piece
// of its output, and "peak" with the MB of memory its VM has used so far.
type Live func(what string, b []byte)

// Through runs a sealed job on the workstation and writes the archive it ends with to out. The
// packages are installed here: the workstation opens nothing it is sent.
func Through(ctx context.Context, j Job, sealed *os.File, out io.Writer, live Live) error {
	if j.Memory > MostMemory || j.Limit > MostTime {
		return Busy("it takes only jobs of at most 2 hours and 6 GB")
	}
	keep := j.keep()
	if keep == "" {
		keep = "-"
	}
	// Before anything is there: it may take minutes, and an unlocked folder there lasts 5. When the job
	// runs here after all, its packages are ready.
	disk, err := pack(ctx, sealed)
	if err != nil {
		return err
	}
	size, err := rewind(sealed)
	if err != nil {
		return err
	}
	var said Capped
	if err = through(ctx, "store job "+strconv.FormatInt(size, 10)+" "+j.Project+" "+keep, sealed, &said); err != nil {
		return err
	}
	name := strings.TrimSpace(said.String())
	started := false
	defer func() {
		if !started {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			through(ctx, "delete "+name, nil, io.Discard)
		}
	}()
	packages, err := give(ctx, disk)
	if err != nil {
		return err
	}
	started = true
	cmd := gated(ctx, "start "+strings.Join([]string{name, j.Image, packages, strconv.Itoa(j.Memory), strconv.Itoa(int(j.Limit.Seconds())), j.Project, keep}, " "))
	var errs Capped
	cmd.Stderr = &errs
	answer, w := io.Pipe()
	cmd.Stdout = w
	split := make(chan error, 1)
	go func() {
		err := apart(answer, out, live)
		io.Copy(io.Discard, answer)
		split <- err
	}()
	err = alive(cmd)
	w.Close()
	wrong := <-split
	if err != nil {
		return reason(err, errs.String())
	}
	if wrong != nil {
		return Broken("its result was not complete")
	}
	return nil
}

// pack installs the job's packages here, or finds them, and returns the path of their disk, or nothing
// when the job has none.
func pack(ctx context.Context, sealed *os.File) (string, error) {
	if _, err := rewind(sealed); err != nil {
		return "", err
	}
	var path, errs Capped
	cmd := Here.script(ctx, "pack", Bun)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = sealed, &path, &errs
	if err := cmd.Run(); err != nil {
		return "", reason(err, errs.String())
	}
	return strings.TrimSpace(path.String()), nil
}

// give stores that disk on the workstation, if it is not there, and returns its name.
func give(ctx context.Context, disk string) (string, error) {
	if disk == "" {
		return "none", nil
	}
	f, err := os.Open(disk)
	if err != nil {
		return "", Busy("the packages were just removed")
	}
	defer f.Close()
	size, err := rewind(f)
	if err != nil {
		return "", err
	}
	name := strings.TrimSuffix(filepath.Base(disk), ".ext4")
	return name, through(ctx, "store packages "+name+" "+strconv.FormatInt(size, 10), f, io.Discard)
}

func rewind(f *os.File) (size int64, err error) {
	fi, err := f.Stat()
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		return 0, Broken("its input cannot be read")
	}
	return fi.Size(), nil
}

func gated(ctx context.Context, request string) *exec.Cmd {
	cmd := ssh(ctx, request)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// through asks the gate one thing.
func through(ctx context.Context, request string, in *os.File, out io.Writer) error {
	var errs Capped
	cmd := gated(ctx, request)
	if in != nil {
		cmd.Stdin = in
	}
	cmd.Stdout, cmd.Stderr = out, &errs
	if err := cmd.Run(); err != nil {
		return reason(err, errs.String())
	}
	return nil
}

// apart takes the pieces out of what the gate sends and writes the rest, the job's archive, to out.
func apart(in io.Reader, out io.Writer, live Live) error {
	w := tar.NewWriter(out)
	for r, left := tar.NewReader(in), int64(600<<20); ; {
		h, err := r.Next()
		if err == io.EOF {
			return w.Close()
		}
		if err != nil {
			return err
		}
		switch h.Name {
		case "started", "live-out", "live-err", "peak":
			if h.Size > piece {
				return errors.New("too large a piece")
			}
			b, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			live(h.Name, b)
		case "out", "err", "files", "exit":
			if left -= h.Size; left < 0 || h.Typeflag != tar.TypeReg {
				return errors.New("too much output")
			}
			if err = w.WriteHeader(&tar.Header{Name: h.Name, Mode: 0600, Size: h.Size}); err != nil {
				return err
			}
			if _, err = io.Copy(w, r); err != nil {
				return err
			}
		default:
			return errors.New("an unknown part")
		}
	}
}
