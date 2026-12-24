package away

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const names = "| Siti Contohnama | 81 |\n| Budi Contohnama | 64 |\n| Ayu Contohnama | 77 |\n"

// school is a repo with a private file, two versions of it in its history, and a list that names it.
func school(t *testing.T) (dir string, git func(...string)) {
	dir = checkout(t, "")
	git = func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	write(t, dir, "PRIVATE.md", "An older version.\n| Rudi Contohnama | 55 |\n| Tono Contohnama | 58 |\n")
	write(t, dir, listName, "# never leaves this Mac\nPRIVATE.md\n")
	write(t, dir, "docs/plan.md", "The plan of this term.\n")
	git("add", "-A")
	git("commit", "-qm", "one")
	write(t, dir, "PRIVATE.md", "Notes for the next one.\n"+names)
	git("commit", "-qam", "two")
	return dir, git
}
func write(t *testing.T, dir, name, text string) {
	t.Helper()
	os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0755)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestKeepHome(t *testing.T) {
	for name, c := range map[string]struct {
		change func(dir string, git func(...string))
		why    string // "" when the rest may go
	}{
		"as committed":           {func(string, func(...string)) {}, ""},
		"changed, not committed": {func(d string, _ func(...string)) { write(t, d, "PRIVATE.md", names+"| Edi Contohnama | 90 |\n") }, ""},
		"renamed in git":         {func(_ string, git func(...string)) { git("mv", "PRIVATE.md", "docs/notes.md") }, "is not there, so it may have another name now"},
		"renamed and committed":  {func(_ string, git func(...string)) { git("mv", "PRIVATE.md", "x.md"); git("commit", "-qm", "x") }, "is not there, so it may have another name now"},
		"renamed by hand":        {func(d string, _ func(...string)) { os.Rename(d+"/PRIVATE.md", d+"/other.md") }, "is not there, so it may have another name now"},
		"deleted":                {func(d string, _ func(...string)) { os.Remove(d + "/PRIVATE.md") }, "is not there, so it may have another name now"},
		"renamed, and a new one": {func(d string, git func(...string)) {
			git("mv", "PRIVATE.md", "x.md")
			write(t, d, "PRIVATE.md", "Empty now.")
			git("add", "-A")
			git("commit", "-qm", "x")
		}, "repeats a private one (x.md)"},
		"copied": {func(d string, git func(...string)) {
			write(t, d, "copy.txt", "Notes for the next one.\n"+names)
			git("add", "-A")
			git("commit", "-qm", "x")
		}, "repeats a private one (copy.txt)"},
		"partly quoted": {func(d string, git func(...string)) {
			write(t, d, "docs/plan.md", "Plan\n  | Siti Contohnama | 81 |\n| Budi Contohnama | 64 |")
			git("commit", "-qam", "x")
		}, "repeats a private one (plan.md)"},
		"an old version quoted": {func(d string, git func(...string)) {
			write(t, d, "old.md", "| Rudi Contohnama | 55 |\n| Tono Contohnama | 58 |")
			git("add", "-A")
			git("commit", "-qm", "x")
		}, "repeats a private one (old.md)"},
		// Names in another shape cannot be recognised, so nothing that is not committed goes.
		"names in a new file":    {func(d string, _ func(...string)) { write(t, d, "x.csv", "Siti,Budi\n") }, "only committed work can go, and x.csv is not"},
		"names in a changed one": {func(d string, _ func(...string)) { write(t, d, "docs/plan.md", "Ask Siti.\n") }, "only committed work can go, and plan.md is not"},
		"names only staged": {func(d string, git func(...string)) {
			write(t, d, "x.csv", "Siti,Budi\n")
			git("add", "x.csv")
		}, "only committed work can go, and x.csv is not"},
		"a change git was told to ignore": {func(d string, git func(...string)) {
			git("update-index", "--assume-unchanged", "docs/plan.md")
			write(t, d, "docs/plan.md", "Ask Siti.\n")
		}, "only committed work can go, and plan.md is not"},
		"list deleted":      {func(d string, _ func(...string)) { os.Remove(filepath.Join(d, listName)) }, "cannot be read"},
		"list unreadable":   {func(d string, _ func(...string)) { os.Chmod(filepath.Join(d, listName), 0) }, "cannot be read"},
		"entry taken away":  {func(d string, _ func(...string)) { write(t, d, listName, "docs/plan.md\n") }, "only committed work can go, and runq.private is not"},
		"list emptied":      {func(d string, _ func(...string)) { write(t, d, listName, "# nothing\n") }, "only committed work can go, and runq.private is not"},
		"entry for nothing": {func(d string, _ func(...string)) { write(t, d, listName, "PRIVATE.md\nreal/\n") }, "is not there, so it may have another name now"},
		"entry outside":     {func(d string, _ func(...string)) { write(t, d, listName, "../x\n") }, "cannot be read"},
		"a broken pattern":  {func(d string, _ func(...string)) { write(t, d, listName, "[x\n") }, "cannot be read"},
		"a link to it": {func(d string, git func(...string)) {
			os.Symlink("PRIVATE.md", d+"/link.md")
			git("add", "-A")
			git("commit", "-qm", "x")
		}, ""},
		"one common line is fine": {func(d string, git func(...string)) {
			write(t, d, "b.md", "Notes for the next one.\nOther text.")
			git("add", "-A")
			git("commit", "-qm", "x")
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir, git := school(t)
			c.change(dir, git)
			// What counts is the archive itself.
			sent, err := sealing(Job{Project: "checks", Root: dir, Argv: []string{"bun", "test"}})
			if c.why != "" {
				if err == nil || !strings.Contains(err.Error(), c.why) || sent != nil {
					t.Fatalf("%v, %v", sent, err)
				}
				for _, line := range strings.Split(names, "\n") {
					if line != "" && strings.Contains(err.Error(), line) {
						t.Fatal("the reason quotes the file")
					}
				}
				return
			}
			if err != nil || sent["src/a.ts"] == "" {
				t.Fatalf("%d files, %v", len(sent), err)
			}
			for name, text := range sent {
				if strings.Contains(name, ".git/") || strings.HasSuffix(name, "PRIVATE.md") || strings.Contains(text, "Contohnama") {
					t.Fatal(name, "was packed")
				}
			}
		})
	}
}

// sealing returns the files of a sealed job by name. A link's text is where it points.
func sealing(j Job) (map[string]string, error) {
	f, err := j.Seal(context.Background())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	f.Seek(0, io.SeekStart)
	sent := map[string]string{}
	for r := tar.NewReader(f); ; {
		h, err := r.Next()
		if err == io.EOF {
			return sent, nil
		}
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(r)
		sent[h.Name] = h.Linkname + string(b)
	}
}

// git names a file by its path, but another file may lie there by way of a link.
func TestSealLinks(t *testing.T) {
	dir := checkout(t, "")
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	write(t, dir, "data/x.csv", "fine\n")
	write(t, dir, ".gitignore", "ignored\ndata\nreal\n")
	git("add", "-fA")
	git("commit", "-qm", "x")
	j := Job{Project: "checks", Root: dir, Argv: []string{"x"}}
	if sent, err := sealing(j); err != nil || sent["src/data/x.csv"] != "fine\n" {
		t.Fatal(sent, err)
	}
	outside := t.TempDir()
	write(t, outside, "x.csv", "outside\n")
	write(t, dir, "real/x.csv", "ignored\n")
	for _, to := range []string{outside, "real"} {
		os.RemoveAll(filepath.Join(dir, "data"))
		os.Symlink(to, filepath.Join(dir, "data"))
		if sent, err := sealing(j); err == nil || !strings.Contains(err.Error(), "is a link") {
			t.Fatal(to, sent, err)
		}
	}
	os.Remove(filepath.Join(dir, "data"))
	os.Symlink(outside+"/x.csv", filepath.Join(dir, "link"))
	if sent, err := sealing(j); err != nil || sent["src/link"] != outside+"/x.csv" {
		t.Fatal(sent["src/link"], err)
	}
	// Another repo inside this one would silently stay behind, with its tests.
	os.Rename(checkout(t, ""), filepath.Join(dir, "inner"))
	if _, err := sealing(j); err == nil || !strings.Contains(err.Error(), "a repo of its own") {
		t.Fatal(err)
	}
}

func TestKeepHomePlaces(t *testing.T) {
	list := func(_ context.Context, dir string, never []string) ([]string, error) {
		s, err := open(context.Background(), dir, never)
		return s.files, err
	}
	dir, git := school(t)
	write(t, dir, "real/a/b.csv", names+"x")
	write(t, dir, "real/c.md", "Another private text.")
	write(t, dir, listName, "PRIVATE.md\nreal/\n")
	git("add", "-A")
	git("commit", "-qm", "folder")
	if files, err := list(context.Background(), dir, nil); err != nil || slices.ContainsFunc(files, func(f string) bool { return strings.HasPrefix(f, "real") }) {
		t.Fatal(files, err)
	}
	// A job in a subfolder obeys the list at the top.
	if files, err := list(context.Background(), filepath.Join(dir, "docs"), nil); err != nil || !slices.Equal(files, []string{"plan.md"}) {
		t.Fatal(files, err)
	}
	write(t, dir, "docs/copy.md", names)
	if _, err := sealing(Job{Project: "checks", Root: filepath.Join(dir, "docs"), Argv: []string{"x"}}); err == nil {
		t.Fatal("a copy in a subfolder would leave")
	}
	// A linked worktree has a .git file, and its own copy of everything.
	os.Remove(filepath.Join(dir, "docs/copy.md"))
	tree := filepath.Join(t.TempDir(), "tree")
	git("worktree", "add", "-q", tree)
	files, err := list(context.Background(), tree, nil)
	if err != nil || slices.Contains(files, ".git") || slices.Contains(files, "PRIVATE.md") {
		t.Fatal(files, err)
	}
	// A branch older than the list: runq knows the file by itself.
	git("rm", "-qr", listName, "real")
	git("commit", "-qm", "no list")
	if files, err = list(context.Background(), dir, []string{"PRIVATE.md"}); err != nil || slices.Contains(files, "PRIVATE.md") {
		t.Fatal(files, err)
	}
	if _, err = list(context.Background(), checkout(t, ""), []string{"PRIVATE.md"}); err == nil {
		t.Fatal("a checkout without the file it must keep back was sent")
	}
}

// A folder that goes along obeys the same rules, and must be the project it should be.
func TestCollect(t *testing.T) {
	dir, _ := school(t)
	home := t.TempDir()
	bank := filepath.Join(home, "library-data")
	os.Rename(checkout(t, ""), bank)
	j := Job{Project: "library", Image: "x", Root: dir, Argv: []string{"bun", "test"}}
	t.Setenv("LIBRARY_DATA_DIR", bank)
	t.Setenv("REAL_DATA_LOCKED", "1")
	t.Setenv("CLOUDFLARE_API_TOKEN", "x")
	sent, err := sealing(j)
	if err != nil || !strings.HasSuffix(sent["job/argv"], "\x00env\x00CHECK_IMAGE=x\x00REAL_DATA_LOCKED=1\x00LIBRARY_DATA_DIR=/work/also/library-data\x00bun\x00test\x00") {
		t.Fatalf("%q %v", sent["job/argv"], err)
	}
	if sent["also/library-data/a.ts"] == "" || sent["src/a.ts"] == "" {
		t.Fatal(len(sent))
	}
	write(t, bank, ".env", "x")
	if _, err = sealing(j); err == nil {
		t.Fatal("the other folder's private file would leave")
	}
	os.Remove(filepath.Join(bank, ".env"))
	// The private lines of one repo are looked for in the other, committed or not.
	write(t, bank, "copy.md", names)
	if _, err = sealing(j); err == nil || !strings.Contains(err.Error(), "copy.md is not") {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x"}} {
		exec.Command("git", append([]string{"-C", bank}, args...)...).Run()
	}
	if _, err = sealing(j); err == nil || !strings.Contains(err.Error(), "repeats a private one (copy.md)") {
		t.Fatal(err)
	}
	t.Setenv("LIBRARY_DATA_DIR", dir)
	if _, err = sealing(j); err == nil {
		t.Fatal("any folder could be sent as the bank")
	}
}
