package queue

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// content is git's hash of all tracked and new files in a checkout as they are now, committed or not,
// or nothing when git cannot tell quickly. The checks repo uses the same one. It changes nothing there: what git writes for it goes to a
// folder that is removed.
func content(top string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	git := func(env []string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", top}, args...)...)
		cmd.Env, cmd.WaitDelay = append(os.Environ(), env...), time.Second
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	paths, err := git(nil, "rev-parse", "--path-format=absolute", "--git-path", "index", "--git-path", "objects")
	index, objects, ok := strings.Cut(paths, "\n")
	if err != nil || !ok {
		return ""
	}
	tmp, err := os.MkdirTemp("", "runq-content-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(tmp)
	b, err := os.ReadFile(index)
	fi, e := os.Stat(index)
	own := filepath.Join(tmp, "index")
	// With its old time: git looks again at files that changed at the moment the index was written.
	if err != nil || e != nil || os.WriteFile(own, b, 0600) != nil || os.Chtimes(own, fi.ModTime(), fi.ModTime()) != nil {
		return ""
	}
	env := []string{"GIT_INDEX_FILE=" + own, "GIT_OBJECT_DIRECTORY=" + tmp, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects}
	if _, err = git(env, "add", "-A"); err != nil {
		return ""
	}
	tree, err := git(env, "write-tree")
	if err != nil {
		return ""
	}
	return tree
}
