package server

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The gate runs as its own program, as sshd starts it.
func TestMain(m *testing.M) {
	if home := os.Getenv("GATE_HOME"); home != "" {
		remote = script
		if os.Getenv("GATE_HURRY") != "" {
			storeTime = 300 * time.Millisecond
		}
		os.Exit(Gate(home, os.Getenv("SSH_ORIGINAL_COMMAND"), os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// script stands for remote.sh. It notes how it was called.
const script = `echo "$*" >>"$HOME/calls"; env >"$HOME/env"
[ ! -e "$HOME/no-$1" ] || { echo "runq-away: someone is using it" >&2; exit 75; }
case $1 in
pack) cat >/dev/null; [ ! -e "$HOME/disk" ] || echo "$HOME/disk/0123456789abcdef.ext4" ;;
run)
  r=$2/result; mkdir "$r"; echo first >"$r/out"; : >"$r/err"; : >"$r/files"; : >"$r/exit"
  for n in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do sleep 0.1; done
  echo second >>"$r/out"; echo 7 >"$r/exit"; COPYFILE_DISABLE=1 tar --format ustar -cf - -C "$r" out err files exit; rm -rf "$2" ;;
esac`

func rig(t *testing.T) (home, base string) {
	t.Helper()
	home = t.TempDir()
	base = filepath.Join(home, ".cache/runq-away")
	os.MkdirAll(base, 0700)
	t.Setenv("HOME", home)
	old := remote
	remote = script
	t.Cleanup(func() { remote = old })
	return home, base
}
func file(t *testing.T, content []byte) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in")
	os.WriteFile(path, content, 0600)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestGateRefuses(t *testing.T) {
	home, base := rig(t)
	os.MkdirAll(filepath.Join(base, "run.hub0123456789ab"), 0700)
	os.MkdirAll(filepath.Join(base, "run.Ab3dEf"), 0700) // of the Mac
	const job, image = "run.hub0123456789ab", "2d2da74042330bb5"
	for _, request := range []string{
		"", "id", "bash", "sh -c id", "sftp", "/usr/lib/openssh/sftp-server", "scp -t /tmp", "rsync --server . x",
		"store", "store job", "store job 0 checks -", "store job -1 checks -", "store job 5 checks", "store job 5 ../x -", "store job 5 checks - ; id", "store job 5 $(id) -",
		"store job 5 checks -\n", "store job 5 checks -\nid", " store job 5 checks -", "store job 9999999999 checks -", "store job 99999999999999999999 checks -", "store job 5 checks never",
		"store packages ../../../x 5", "store packages 0123456789ABCDEF 5", "store packages 0123456789abcdef 9999999999", "store packages 0123456789abcdef/../x 5",
		"start ../" + job + " " + image + " none 4000 60 checks -", "start run.Ab3dEf " + image + " none 4000 60 checks -", "start /etc " + image + " none 4000 60 checks -",
		"start " + job + " ../../x none 4000 60 checks -", "start " + job + " " + image + " /etc/passwd 4000 60 checks -", "start " + job + " " + image + " none 6001 60 checks -",
		"start " + job + " " + image + " none 4000 7201 checks -", "start " + job + " " + image + " none 4000 60 checks - x", "start " + job + " " + image + " none 4000 60 `id` -",
		"start " + job + " " + image + ",readonly=off none 4000 60 checks -",
		"delete", "delete /", "delete ..", "delete run.Ab3dEf", "delete " + job + "/..", "delete " + job + " ../x", "delete run.hub*",
	} {
		var out, errs bytes.Buffer
		if code := Gate(home, request, file(t, []byte("12345")), &out, &errs); code != 76 || out.Len() > 0 || errs.String() != "runq-away: the gate does not do that\n" {
			t.Errorf("%q: %d %q %q", request, code, out.String(), errs.String())
		}
	}
	if _, err := os.Stat(filepath.Join(home, "calls")); err == nil {
		t.Error("the script ran")
	}
	if left, _ := os.ReadDir(base); len(left) != 2 {
		t.Error("something was made or removed", left)
	}
}

func TestStore(t *testing.T) {
	home, base := rig(t)
	ask := func(request, in string) (int, string) {
		var out bytes.Buffer
		code := Gate(home, request, file(t, []byte(in)), &out, io.Discard)
		return code, strings.TrimSpace(out.String())
	}
	content := "x" + strings.Repeat("\x00", 200<<10) + "y" + strings.Repeat("\x00", 70<<10)
	code, name := ask("store job 276482 checks others", content)
	if b, err := os.ReadFile(filepath.Join(base, name, "input.tar")); code != 0 || err != nil || string(b) != content {
		t.Fatal(code, name, err, len(b))
	}
	if code, name := ask("store job 9 checks -", "short"); code != 75 || name != "" {
		t.Error("half a job was stored", code, name)
	}
	if _, name := ask("store job 2 checks -", "longer"); name == "" {
		t.Error("not stored")
	} else if b, _ := os.ReadFile(filepath.Join(base, name, "input.tar")); string(b) != "lo" {
		t.Errorf("more than said was stored: %q", b)
	}
	for range 4 {
		ask("store job 1 checks -", "x")
	}
	if code, _ := ask("store job 1 checks -", "x"); code != 77 {
		t.Error("a seventh job was stored", code)
	}
	if code, _ := ask("delete "+name, ""); code != 0 {
		t.Error(code)
	}
	if _, err := os.Stat(filepath.Join(base, name)); err == nil {
		t.Error("it was not deleted")
	}

	disk := filepath.Join(base, "hub-packages", "0123456789abcdef.ext4")
	os.WriteFile(filepath.Join(home, "no-free"), nil, 0600)
	if code, _ := ask("store packages 0123456789abcdef 5", "first"); code != 75 {
		t.Error("a disk was stored while the server is switched off")
	}
	os.Remove(filepath.Join(home, "no-free"))
	if code, _ := ask("store packages 0123456789abcdef 9", "short"); code != 75 {
		t.Error("half a disk was stored")
	}
	if left, _ := os.ReadDir(filepath.Dir(disk)); len(left) != 0 {
		t.Error("something was left of it")
	}
	ask("store packages 0123456789abcdef 5", "first")
	ask("store packages 0123456789abcdef 5", "other")
	if b, _ := os.ReadFile(disk); string(b) != "first" {
		t.Errorf("stored packages were replaced: %q", b)
	}
	for i, name := range []string{"b", "a"} { // together more than homelab may store
		path := filepath.Join(filepath.Dir(disk), strings.Repeat(name, 16)+".ext4")
		os.WriteFile(path, nil, 0600)
		os.Truncate(path, 4<<30)
		at := time.Now().Add(-time.Duration(i+1) * time.Hour)
		os.Chtimes(path, at, at)
	}
	ask("store packages 1111111111111111 5", "newer")
	names := []string{}
	left, _ := os.ReadDir(filepath.Dir(disk))
	for _, f := range left {
		names = append(names, f.Name()[:1])
	}
	if !slices.Equal(names, []string{"0", "1", "b"}) {
		t.Error("left:", names)
	}
}

// A whole job, with the gate as its own program behind a stand-in for ssh.
func TestThrough(t *testing.T) {
	home, base := rig(t) // homelab's
	there := t.TempDir() // the workstation's
	base = filepath.Join(there, ".cache/runq-away")
	os.MkdirAll(base, 0700)
	os.Mkdir(filepath.Join(home, "disk"), 0700)
	os.WriteFile(filepath.Join(home, "disk/0123456789abcdef.ext4"), []byte("packages"), 0600)
	old := ssh
	defer func() { ssh = old }()
	ssh = func(ctx context.Context, request string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0])
		cmd.Env = append(os.Environ(), "GATE_HOME="+there, "SSH_ORIGINAL_COMMAND="+request, "BASH_ENV=/dev/null", "SECRET=x")
		return cmd
	}
	job := Job{Project: "checks", Image: "2d2da74042330bb5", Memory: 4000, Limit: time.Minute, Spare: true}
	var out bytes.Buffer
	heard := map[string]string{}
	live := func(what string, b []byte) { heard[what] += string(b) + "." }
	if err := Through(context.Background(), job, file(t, []byte("sealed")), &out, live); err != nil {
		t.Fatal(err)
	}
	parts := map[string]string{}
	for r := tar.NewReader(&out); ; {
		h, err := r.Next()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(r)
		parts[h.Name] = string(b)
	}
	if parts["out"] != "first\nsecond\n" || parts["exit"] != "7\n" || len(parts) != 4 {
		t.Errorf("%q", parts)
	}
	if heard["started"] != "." || heard["live-out"] != "first\n." {
		t.Errorf("heard %q", heard)
	}
	calls, _ := os.ReadFile(filepath.Join(there, "calls"))
	if s := string(calls); !strings.HasPrefix(s, "ready checks always\nfree\nrun "+base+"/run.hub") || !strings.HasSuffix(s, " 2d2da74042330bb5 "+Bun+" 4000 60 checks always 0123456789abcdef\n") {
		t.Errorf("%q", s)
	}
	if b, _ := os.ReadFile(filepath.Join(base, "hub-packages/0123456789abcdef.ext4")); string(b) != "packages" {
		t.Errorf("packages %q", b)
	}
	if env, _ := os.ReadFile(filepath.Join(there, "env")); strings.Contains(string(env), "SECRET") || strings.Contains(string(env), "BASH_ENV") {
		t.Errorf("the caller's variables came along: %s", env)
	}

	// It says no: nothing stays there.
	for _, step := range []string{"ready", "run"} {
		os.WriteFile(filepath.Join(there, "no-"+step), nil, 0600)
		if err := Through(context.Background(), job, file(t, []byte("sealed")), io.Discard, live); err != Busy("someone is using it") {
			t.Error(step, err)
		}
		os.Remove(filepath.Join(there, "no-"+step))
	}
	os.WriteFile(filepath.Join(home, "no-pack"), nil, 0600)
	clean, _ := filepath.Glob(filepath.Join(base, "run.hub*"))
	for _, dir := range clean { // of the script that said no, whose real one removes it
		os.RemoveAll(dir)
	}
	if err := Through(context.Background(), job, file(t, []byte("sealed")), io.Discard, live); err == nil {
		t.Error("it ran without its packages")
	}
	if left, _ := filepath.Glob(filepath.Join(base, "run.hub*")); len(left) != 0 {
		t.Error("left there:", left)
	}
	job.Limit = 3 * time.Hour
	if err := Through(context.Background(), job, file(t, nil), io.Discard, live); !errors.As(err, new(Busy)) {
		t.Error(err)
	}
}

// Who starts to store something and then sends nothing holds up the others only for a while.
func TestStalled(t *testing.T) {
	home, _ := rig(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "GATE_HOME="+home, "GATE_HURRY=1", "SSH_ORIGINAL_COMMAND=store job 5 checks -")
	in, _ := cmd.StdinPipe()
	defer in.Close()
	cmd.Start()
	ended := make(chan bool)
	go func() { cmd.Process.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("it still waits")
	}
	if code := Gate(home, "store job 1 checks -", file(t, []byte("x")), io.Discard, io.Discard); code != 0 {
		t.Fatal("the next one cannot store:", code)
	}
}

// homelab takes only the parts it knows from the workstation.
func TestApart(t *testing.T) {
	for name, want := range map[string]bool{"exit": true, "live-out": true, "../exit": false, "job.json": false} {
		var in, out bytes.Buffer
		w := tar.NewWriter(&in)
		w.WriteHeader(&tar.Header{Name: name, Size: 1, Mode: 0600})
		w.Write([]byte("0"))
		w.Close()
		if err := apart(&in, &out, func(string, []byte) {}); (err == nil) != want {
			t.Errorf("%s: %v", name, err)
		}
	}
}
