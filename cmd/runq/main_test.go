package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoose(t *testing.T) {
	repo, bare := t.TempDir(), t.TempDir()
	os.Mkdir(filepath.Join(repo, ".git"), 0755)
	for command, want := range map[string]bool{
		"bun /var/folders/x/T/tmp.a/two.ts": true, "bun --bun /private/tmp/a.ts 5": true, "bash /tmp/run.sh": true, "node /private/var/folders/x/run.mjs": true,
		"bun scripts/a.ts /tmp/out": false, "bun test": false, "/tmp/run.sh": false, "swift build": false, "bun": false,
		"bash -c exec_>$1 _ /var/folders/x/run.log": false, // a part of the checks repo's ./check
	} {
		if got := loose(repo, strings.Fields(command)); got != want {
			t.Errorf("%q: %t", command, got)
		}
	}
	if !loose(bare, []string{"bun", "a.ts"}) || loose(bare, []string{"swift", "build"}) {
		t.Error("outside a checkout")
	}
}
