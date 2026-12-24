package queue

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The same files give the same hash, committed or not and in any checkout. git's own state stays.
func TestContent(t *testing.T) {
	git := func(dir string, args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", args, out)
		}
		return string(out)
	}
	write := func(dir, name, text string) { os.WriteFile(filepath.Join(dir, name), []byte(text), 0644) }
	dir := t.TempDir()
	git(dir, "init", "-q")
	write(dir, "a", "1")
	write(dir, ".gitignore", "ignored\n")
	git(dir, "add", "-A")
	git(dir, "commit", "-qm", "x")
	other := filepath.Join(t.TempDir(), "other")
	git(dir, "worktree", "add", "-q", other)
	first := content(dir)
	if first == "" || content(other) != first {
		t.Fatal("two equal checkouts:", first, content(other))
	}
	write(dir, "ignored", "x")
	if content(dir) != first {
		t.Error("an ignored file counts")
	}
	write(dir, "a", "2")
	write(dir, "new", "3")
	before, objects := git(dir, "status", "--porcelain"), git(dir, "count-objects")
	changed := content(dir)
	if changed == first || changed == "" {
		t.Error("changes do not count")
	}
	if git(dir, "status", "--porcelain") != before || git(dir, "count-objects") != objects || !strings.Contains(before, "?? new") {
		t.Error("it changed the checkout")
	}
	git(dir, "add", "-A")
	git(dir, "commit", "-qm", "y")
	if content(dir) != changed {
		t.Error("the commit of the same files counts as a change")
	}
	if content(t.TempDir()) != "" {
		t.Error("a folder without git has a hash")
	}
}
