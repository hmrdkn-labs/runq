package mac

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const id = "0123456789a-0123"

// Files come back into the checkout they were made from, also after more commits, but into no other.
func TestBack(t *testing.T) {
	for name, c := range map[string]struct {
		then func(dir string, git func(...string))
		here bool
	}{
		"as it was":    {func(string, func(...string)) {}, true},
		"more commits": {func(_ string, git func(...string)) { git("commit", "-q", "--allow-empty", "-m", "two") }, true},
		"other branch": {func(_ string, git func(...string)) { git("checkout", "-qb", "other") }, false},
		"older commit": {func(_ string, git func(...string)) { git("reset", "-q", "--hard", "HEAD~1") }, false},
		"another repo": {func(dir string, git func(...string)) {
			os.RemoveAll(filepath.Join(dir, ".git"))
			git("init", "-qb", "main")
		}, false},
		"no repo there": {func(dir string, _ func(...string)) { os.RemoveAll(filepath.Join(dir, ".git")) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv("HOME", t.TempDir())
			dir := t.TempDir()
			run := func(args ...string) {
				if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %s", args, out)
				}
			}
			run("init", "-qb", "main")
			run("commit", "-q", "--allow-empty", "-m", "zero")
			run("commit", "-q", "--allow-empty", "-m", "one")
			if err := remember(id, sent{Root: dir, Bring: []string{"out"}, Commit: git(ctx, dir, "rev-parse", "HEAD"), Branch: branch(ctx, dir)}); err != nil {
				t.Fatal(err)
			}
			c.then(dir, run)
			var files bytes.Buffer
			w := tar.NewWriter(&files)
			w.WriteHeader(&tar.Header{Name: "out/a", Typeflag: tar.TypeReg, Mode: 0600, Size: 3})
			w.Write([]byte("new"))
			w.Close()
			err := back(ctx, id, files.Bytes())
			_, e := os.Stat(filepath.Join(dir, "out/a"))
			if (err == nil) != c.here || (e == nil) != c.here {
				t.Fatal(err, e)
			}
			if kept, _ := os.ReadFile(filepath.Join(folder(), id+".files.tar")); !c.here && (!bytes.Equal(kept, files.Bytes()) || !strings.Contains(err.Error(), id)) {
				t.Fatal("the files were not kept", err)
			}
		})
	}
}

type full struct{}

func (full) Write([]byte) (int, error) { return 0, errors.New("no space left") }

func TestShow(t *testing.T) {
	parts := map[string][]byte{"out": []byte("x"), "err": []byte("y")}
	if show(parts, io.Discard, io.Discard) != nil || show(parts, full{}, io.Discard) == nil || show(parts, io.Discard, full{}) == nil {
		t.Error("an output that was cut looked whole")
	}
}
