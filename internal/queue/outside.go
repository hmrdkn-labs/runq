package queue

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Agents run small test files all day, about 0.2 GB for ten seconds each. Waiting for those would
// starve the queue.
var testMemory int64 = 500 << 20

// Older than this it is a session someone left open, not a test.
const outsideLimit = time.Hour

// outsideTest is what a large test program is called.
const outsideTest = "test program"

// loose is a heavy job that did not go through the queue.
type loose struct {
	pid  int
	what string
}

var (
	goTool     = regexp.MustCompile(`/pkg/tool/[a-z]+_[a-z0-9]+/(compile|link|asm|cgo)$`)
	automated  = regexp.MustCompile(` (--headless|--remote-debugging-(pipe|port)|--?juggler-pipe|--inspector-pipe)\b`)
	browser    = regexp.MustCompile(`(?i)chrom|edge|brave|firefox|nightly|playwright`)
	shell      = regexp.MustCompile(`^-?(ba|z|da)?sh$`)
	runtime    = regexp.MustCompile(`^(bun|node|deno|python[\d.]*|ruby|java|.+\.test)$`)
	testRunner = regexp.MustCompile(`(^|/)(vitest|jest|playwright|mocha|pytest)([./]|$)`)
)

func heavyTool(command string) (string, bool) {
	args := strings.Fields(command)
	if len(args) == 0 {
		return "", false
	}
	tool := filepath.Base(args[0])
	switch tool {
	case "xcodebuild", "swift-build", "swift-test", "swift-frontend", "rustc", "simctl", "bazel", "bazelisk":
		return tool, true
	case "go":
		if len(args) > 1 {
			switch args[1] {
			case "build", "test", "vet", "install", "generate":
				return "go " + args[1], true
			case "mod":
				return "go mod download", len(args) > 2 && args[2] == "download"
			}
		}
	}
	return tool, goTool.MatchString(args[0])
}

// program is the lower-case name a command starts with.
func program(command string) string {
	first, _, _ := strings.Cut(command, " ")
	return strings.ToLower(filepath.Base(first))
}
func testProgram(command string) bool {
	name := program(command)
	if testRunner.MatchString(name) || strings.HasSuffix(name, ".test") {
		return true
	}
	if !runtime.MatchString(name) || strings.Contains(command, "mcp") {
		return false
	}
	words := slices.DeleteFunc(strings.Fields(command)[1:], func(s string) bool { return strings.HasPrefix(s, "-") })
	words = words[:min(2, len(words))] // the rest are the tool's own arguments
	return slices.ContainsFunc(words, func(s string) bool { return s == "test" || testRunner.MatchString(s) })
}

// executable is the file a process runs. A command line alone cannot tell: a search for "--headless"
// has it there too.
func executable(pid int) string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 4 {
		return ""
	}
	path, _, _ := bytes.Cut(b[4:], []byte{0})
	return string(path)
}

// outside finds the heavy jobs that run without a turn: build tools, test browsers with the script
// that drives them, and large test programs. A person's own browser is not automated. A browser
// whose script is gone, or that belongs to an agent's app, may stay open for days, so neither counts.
func outside(table map[int]process, skip func(pid int) bool) ([]loose, error) {
	out, err := output("ps", "-Awwo", "pid=,rss=,command=")
	if err != nil {
		return nil, fmt.Errorf("cannot list running tools: %w", err)
	}
	commands, memory := map[int]string{}, map[int]int64{}
	for line := range strings.SplitSeq(string(out), "\n") {
		id, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		size, command, _ := strings.Cut(strings.TrimSpace(rest), " ")
		if pid, e := strconv.Atoi(id); e == nil {
			kb, _ := strconv.ParseInt(size, 10, 64)
			commands[pid], memory[pid] = strings.TrimSpace(command), kb<<10
		}
	}
	oldest := time.Now().Add(-outsideLimit).Unix()
	found := []loose{}
	add := func(pid int, what string) {
		if !skip(pid) && !slices.ContainsFunc(found, func(l loose) bool { return l.pid == pid }) {
			found = append(found, loose{pid, what})
		}
	}
	tests := map[int]int64{}
	for pid, command := range commands {
		if tool, heavy := heavyTool(command); heavy {
			add(pid, tool)
			continue
		}
		p, ok := table[pid]
		if !ok || p.started < oldest {
			continue
		}
		if testProgram(command) {
			tests[pid] = 0
		}
		if automated.MatchString(command) && !strings.Contains(command, " --type=") && browser.MatchString(filepath.Base(executable(pid))) {
			script := p.parent
			for shell.MatchString(program(commands[script])) {
				script = table[script].parent
			}
			if c := commands[script]; runtime.MatchString(program(c)) && !strings.Contains(c, "mcp") {
				add(script, "test browser")
			}
		}
	}
	for pid := range memory {
		for test := range tests {
			if under(table, pid, test) {
				tests[test] += memory[pid]
			}
		}
	}
	for pid, size := range tests {
		if size >= testMemory {
			add(pid, outsideTest)
		}
	}
	slices.SortFunc(found, func(a, b loose) int { return a.pid - b.pid })
	return found, nil
}
