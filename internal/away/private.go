package away

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// listName is a committed file at the top of a repo. It names files that never leave this Mac, one
// path or pattern a line: "PRIVATE.md", "notes/*.md", or a folder, "real/". "#" starts a comment.
const listName = "runq.private"

// keepHome takes the repo's private files out of files, which are paths from its top, and returns
// their lines, so that a file which is or quotes one under another name can be refused. Every doubt is
// an error, and then nothing is sent: a list that cannot be read, or an entry that matches nothing
// (the file may have another name now). never holds the entries runq itself knows, for branches that
// are older than the list. owns tells whether the repo has private files at all.
func keepHome(ctx context.Context, top string, files, never []string) (public []string, known quotes, owns bool, err error) {
	entries, err := privateEntries(ctx, top)
	if err != nil {
		return nil, nil, false, err
	}
	entries = append(entries, never...)
	if len(entries) == 0 {
		return files, nil, false, nil
	}
	private := []string{}
	for _, entry := range entries {
		found := false
		for _, f := range files {
			if matches(entry, f) {
				private, found = append(private, f), true
			}
		}
		if !found {
			return nil, nil, false, fmt.Errorf("the private file %s is not there, so it may have another name now", entry)
		}
	}
	if known, err = privateLines(ctx, top, private); err != nil {
		return nil, nil, false, err
	}
	for _, f := range files {
		if !slices.Contains(private, f) {
			public = append(public, f)
		}
	}
	return public, known, true, nil
}

// privateEntries joins the committed list with the one in the working folder, so that a change that
// is not committed can add an entry but not take one away.
func privateEntries(ctx context.Context, top string) ([]string, error) {
	var entries []string
	add := func(b []byte) error {
		for line := range strings.SplitSeq(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if _, err := path.Match(line, ""); err != nil || !filepath.IsLocal(line) {
				return fmt.Errorf("%s has an entry that cannot be read", listName)
			}
			if !slices.Contains(entries, line) {
				entries = append(entries, line)
			}
		}
		return nil
	}
	committed, err := exec.CommandContext(ctx, "git", "-C", top, "ls-tree", "--name-only", "HEAD", "--", listName).Output()
	if err != nil {
		return nil, fmt.Errorf("git cannot tell whether there is a %s", listName)
	}
	if len(committed) > 0 {
		b, err := exec.CommandContext(ctx, "git", "-C", top, "show", "HEAD:"+listName).Output()
		if err != nil {
			return nil, fmt.Errorf("%s cannot be read", listName)
		}
		if err = add(b); err != nil {
			return nil, err
		}
	}
	b, err := os.ReadFile(filepath.Join(top, listName))
	switch {
	case errors.Is(err, os.ErrNotExist) && len(committed) == 0:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("%s cannot be read", listName)
	}
	if err = add(b); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%s names no file", listName)
	}
	return entries, nil
}
func matches(entry, file string) bool {
	if folder, ok := strings.CutSuffix(entry, "/"); ok {
		return strings.HasPrefix(file, folder+"/")
	}
	ok, _ := path.Match(entry, file)
	return ok || entry == file
}

// quotes are the lines of private files, in every version git still has.
type quotes map[string]bool

func privateLines(ctx context.Context, top string, private []string) (quotes, error) {
	known := quotes{}
	for _, f := range private {
		b, err := os.ReadFile(filepath.Join(top, f))
		if err != nil {
			return nil, errors.New("a private file cannot be read")
		}
		known.add(b)
	}
	log, err := exec.CommandContext(ctx, "git", append([]string{"-C", top, "log", "--all", "-m", "--no-renames", "--raw", "--no-abbrev", "--format=", "--"}, private...)...).Output()
	if err != nil {
		return nil, errors.New("the history of the private files cannot be read")
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(log), "\n") {
		// :100644 100644 <old blob> <new blob> M<tab>path
		if fields := strings.Fields(line); len(fields) > 4 {
			seen[fields[2]], seen[fields[3]] = true, true
		}
	}
	for blob := range seen {
		if strings.Trim(blob, "0") == "" {
			continue
		}
		b, err := exec.CommandContext(ctx, "git", "-C", top, "cat-file", "blob", blob).Output()
		if err != nil {
			return nil, errors.New("the history of the private files cannot be read")
		}
		known.add(b)
	}
	return known, nil
}

// long leaves out lines that any two files may share, such as a bracket or a short heading.
const long = 12

func (q quotes) add(b []byte) {
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) >= long {
			q[string(line)] = true
		}
	}
	if whole := bytes.TrimSpace(b); len(whole) > 0 {
		q["\x00"+string(whole)] = true
	}
}

// quotedIn is true for a copy, and for a file with two lines of a private one. One line may be chance.
func (q quotes) quotedIn(b []byte) bool {
	if q["\x00"+string(bytes.TrimSpace(b))] {
		return true
	}
	shared := map[string]bool{}
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if line = bytes.TrimSpace(line); q[string(line)] {
			if shared[string(line)] = true; len(shared) > 1 {
				return true
			}
		}
	}
	return false
}
