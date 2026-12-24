package away

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hmrdkn-labs/runq/internal/queue"
)

// private files never leave, whether git ignores them or not.
var private = regexp.MustCompile(`(?i)(^|/)(\.env[^/]*|[^/]*\.env|\.dev\.vars|\.dev\.vars\.[^/]*|[^/]*\.(pem|key|p8|p12|pfx|age|(sqlite3?|db)(-(wal|shm|journal))?)|id_(rsa|ed25519)[^/]*|\.npmrc|\.netrc|credentials[^/]*)$`)

// dataEnv is the checks repo's list of the names of variables. It holds no value.
const dataEnv = "checks/product/data.env"

// source is a checkout, or a folder in one, with what may leave it.
type source struct {
	root  string
	files []string          // from root
	head  map[string]string // the committed blob of each file, from root
	known quotes            // lines of its private files
	owns  bool              // it has private files
}

// Seal writes what the VM reads to a nameless file: the checkout under src, and what to run under
// job. Each file is read once, and the bytes that were checked are the bytes that go. A repo with
// private files sends only what is committed: names of people in a new text cannot be recognised.
func (j Job) Seal(ctx context.Context) (sealed *os.File, err error) {
	p := projects[j.Project]
	main, err := open(ctx, j.Root, p.private)
	if err != nil {
		return nil, err
	}
	sources, places := []source{main}, []string{"src/"}
	env := []string{"CHECK_IMAGE=" + j.Image} // the checks repo's picture check draws right there when it is the product's image
	for _, name := range p.env {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	for variable, name := range p.folders {
		folder := os.Getenv(variable)
		if folder == "" {
			continue
		}
		if queue.Project(folder) != name {
			return nil, fmt.Errorf("%s does not name a checkout of %s", variable, name)
		}
		s, err := open(ctx, folder, projects[name].private)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		sources, places = append(sources, s), append(places, "also/"+name+"/")
		env = append(env, variable+"=/work/also/"+name)
	}
	known, owns := quotes{}, false
	for _, s := range sources {
		owns = owns || s.owns
		for line := range s.known {
			known[line] = true
		}
	}

	if sealed, err = os.CreateTemp("", "runq-sealed-*"); err != nil {
		return nil, err
	}
	os.Remove(sealed.Name()) // it goes with this process, however that ends
	defer func() {
		if err != nil {
			sealed.Close()
			sealed = nil
		}
	}()
	t := tar.NewWriter(sealed)
	add := func(name string, words []string) error {
		var b []byte
		for _, w := range words {
			b = append(append(b, w...), 0)
		}
		if err := t.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(b))}); err != nil {
			return err
		}
		_, err := t.Write(b)
		return err
	}
	argv := append(append([]string{"bash", "-c", prepare, "runq-away", "env"}, env...), j.there()...)
	if err = add("job/argv", argv); err != nil {
		return nil, err
	}
	folders := []string{}
	for _, f := range j.Bring {
		folders = append(folders, "./"+f) // a name with a leading dash is no option
	}
	if err = add("job/collect", folders); err != nil {
		return nil, err
	}
	for i, s := range sources {
		if err = s.pack(ctx, t, places[i], known, owns); err != nil {
			return nil, err
		}
	}
	return sealed, t.Close()
}

func (s source) pack(ctx context.Context, t *tar.Writer, place string, known quotes, onlyCommitted bool) error {
	dir, err := os.OpenRoot(s.root) // nothing outside it can be read
	if err != nil {
		return err
	}
	defer dir.Close()
	real := map[string]bool{".": true}
	for _, f := range s.files {
		if err = realFolder(dir, filepath.Dir(f), real, false); err != nil {
			return err
		}
		fi, err := dir.Lstat(f)
		if err != nil {
			return errors.New("a file went away while it was packed")
		}
		h := &tar.Header{Name: place + f, Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime()}
		var b []byte
		switch {
		case fi.Mode()&os.ModeSymlink != 0: // sent as a link, without what it points to
			if h.Linkname, err = dir.Readlink(f); err != nil {
				return err
			}
			h.Typeflag = tar.TypeSymlink
			b = []byte(h.Linkname)
		case fi.Mode().IsRegular():
			if b, err = dir.ReadFile(f); err != nil {
				return errors.New("a file cannot be read")
			}
			h.Size = int64(len(b))
		default:
			return fmt.Errorf("%s is no plain file", filepath.Base(f))
		}
		if blob(b) != s.head[f] {
			if onlyCommitted {
				return fmt.Errorf("this repo has private files, so only committed work can go, and %s is not", filepath.Base(f))
			}
			// What is not committed yet has not passed the project's own secret check.
			scan := exec.CommandContext(ctx, "gitleaks", "stdin", "--no-banner", "--redact", "--log-level", "error")
			scan.Stdin = bytes.NewReader(b)
			if scan.Run() != nil {
				return fmt.Errorf("a changed file may hold a secret (%s)", filepath.Base(f))
			}
		}
		if known.quotedIn(b) {
			return fmt.Errorf("a file repeats a private one (%s)", filepath.Base(f))
		}
		if err = t.WriteHeader(h); err != nil {
			return err
		}
		if h.Typeflag != tar.TypeSymlink {
			if _, err = t.Write(b); err != nil {
				return err
			}
		}
	}
	return nil
}

// realFolder refuses a link among the folders of a path: git knows the files by this path, but
// others lie there now. seen holds folders that were looked at. create makes those that are missing.
func realFolder(dir *os.Root, folder string, seen map[string]bool, create bool) error {
	if seen[folder] {
		return nil
	}
	if err := realFolder(dir, filepath.Dir(folder), seen, create); err != nil {
		return err
	}
	fi, err := dir.Lstat(folder)
	if create && errors.Is(err, os.ErrNotExist) {
		if err = dir.Mkdir(folder, 0755); err == nil {
			fi, err = dir.Lstat(folder)
		}
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("the folder %s is a link or a file", filepath.Base(folder))
	}
	seen[folder] = true
	return nil
}

// blob is git's name for these bytes.
func blob(b []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// open lists the files below root that git knows or would add, so ignored ones and git's own folder
// never leave. never names files that stay here, beside the repo's own list.
func open(ctx context.Context, root string, never []string) (source, error) {
	var none source
	out, err := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return none, errors.New("it is not a git checkout")
	}
	top := strings.TrimSuffix(string(out), "\n")
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return none, err
	}
	below, err := filepath.Rel(top, real)
	if err != nil || !filepath.IsLocal(below) {
		return none, errors.New("it is not inside its checkout")
	}
	git := func(args ...string) ([]string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", top}, args...)...).Output()
		if err != nil {
			return nil, fmt.Errorf("git %s failed", args[0])
		}
		return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
	}
	named, err := git("ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return none, err
	}
	all := []string{}
	for _, f := range named {
		fi, err := os.Lstat(filepath.Join(top, f))
		if err != nil {
			continue // deleted, not committed
		}
		if fi.IsDir() {
			return none, fmt.Errorf("%s is a repo of its own, which would not go along", filepath.Base(f))
		}
		if !slices.Contains(all[max(0, len(all)-1):], f) { // a conflict names a file more than once
			all = append(all, f)
		}
	}
	s := source{root: real, head: map[string]string{}}
	if all, s.known, s.owns, err = keepHome(ctx, top, all, never); err != nil {
		return none, err
	}
	inside := func(f string) (string, bool) {
		if below == "." {
			return f, true
		}
		return strings.CutPrefix(f, below+"/")
	}
	for _, f := range all {
		f, ok := inside(f)
		if !ok {
			continue
		}
		if private.MatchString(f) && !strings.HasSuffix(f, ".example") && f != dataEnv || slices.Contains(strings.Split(f, "/"), ".git") {
			return none, fmt.Errorf("the checkout has a private file (%s)", filepath.Base(f))
		}
		s.files = append(s.files, f)
	}
	tree, err := git("ls-tree", "-r", "-z", "HEAD")
	if err != nil {
		return none, err
	}
	for _, line := range tree { // <mode> <type> <blob><tab><path>
		about, f, _ := strings.Cut(line, "\t")
		if f, ok := inside(f); ok {
			s.head[f] = about[strings.LastIndex(about, " ")+1:]
		}
	}
	return s, nil
}
