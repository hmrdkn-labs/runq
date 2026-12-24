package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hmrdkn-labs/runq/internal/away"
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

func TestSettle(t *testing.T) {
	all, some := []string{"bun", "test"}, []string{"bun", "test", "./a.test.ts"}
	const second = "runq: passed at the second try: "
	for name, c := range map[string]struct {
		there  away.Result
		codes  []int // of the runs here, in order
		code   int
		says   string
		silent string
	}{
		"passed there":         {away.Result{Passed: true}, nil, 0, "", second},
		"a random case":        {away.Result{Failed: true, Tests: []string{"a"}, Cases: []string{"a: { seed: 1 }"}, Again: some}, nil, 1, "", second},
		"fails here too":       {away.Result{Failed: true, Tests: []string{"a"}, Again: some}, []int{3}, 3, "", second},
		"passes here":          {away.Result{Failed: true, Tests: []string{"a", "b"}, Again: some}, []int{0, 0}, 0, second + "a\n" + second + "b\n", ""},
		"fails beside others":  {away.Result{Failed: true, Tests: []string{"a"}, Again: some}, []int{0, 1}, 1, "", second},
		"files cannot be told": {away.Result{Failed: true, Tests: []string{"a"}}, []int{0}, 0, second + "a\n", ""},
		"it named no test":     {away.Result{Failed: true}, []int{0}, 0, second + "(it named no test)\n", ""},
		"the PC was busy":      {away.Result{Why: "busy"}, []int{0}, 0, "", second},
		"never sent":           {away.Result{}, []int{4}, 4, "", second},
	} {
		var said bytes.Buffer
		ran := 0
		code := settle(c.there, all, func(argv []string) int {
			if want := len(c.codes) == 2 && ran == 0 || len(c.codes) == 1 && c.there.Again != nil; want != (len(argv) == 3) {
				t.Errorf("%s: run %d was %q", name, ran, argv)
			}
			ran++
			return c.codes[ran-1]
		}, &said)
		if code != c.code || ran != len(c.codes) || !strings.Contains(said.String(), c.says) || c.silent != "" && strings.Contains(said.String(), c.silent) {
			t.Errorf("%s: code %d after %d runs, said %q", name, code, ran, said.String())
		}
	}
}
