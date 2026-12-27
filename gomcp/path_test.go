package gomcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// realTempDir is t.TempDir without symlinks (macOS puts it behind one), since
// SafeJoin returns resolved paths.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSafeJoinStaysInsideRoot(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := SafeJoin(root, "ok.txt")
	if err != nil {
		t.Fatalf("SafeJoin: %v", err)
	}
	if got != filepath.Join(root, "ok.txt") {
		t.Fatalf("got %q, want file inside root", got)
	}
}

func TestSafeJoinRejectsTraversal(t *testing.T) {
	root := realTempDir(t)
	cases := []string{
		"..",
		"../etc/passwd",
		"foo/../../etc/passwd",
		filepath.Join("..", "..", "etc", "passwd"),
	}
	// An absolute path that is not under root must also be rejected.
	// On Unix Join(root, "/etc/passwd") becomes /etc/passwd.
	cases = append(cases, "/etc/passwd")

	for _, p := range cases {
		got, err := SafeJoin(root, p)
		if err == nil {
			t.Errorf("SafeJoin(%q) = %q, want error", p, got)
		}
	}
}

func TestSafeJoinRejectsAdjacentPrefix(t *testing.T) {
	// /tmp/project vs /tmp/project-evil — a naive HasPrefix check fails here.
	base := realTempDir(t)
	root := filepath.Join(base, "project")
	evil := filepath.Join(base, "project-evil")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(evil, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evil, "secret"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := SafeJoin(root, filepath.Join("..", "project-evil", "secret"))
	if err == nil {
		t.Fatalf("adjacent-prefix escape succeeded: %s", got)
	}
}

func TestSafeJoinRejectsSymlinkEscape(t *testing.T) {
	root := realTempDir(t)
	outside := realTempDir(t)
	target := filepath.Join(outside, "secret")
	if err := os.WriteFile(target, []byte("classified"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "leak")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	got, err := SafeJoin(root, "leak")
	if err == nil {
		t.Fatalf("symlink escape succeeded: %s", got)
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("escaped path leaked in return value: %s", got)
	}
}

func TestSafeJoinAbsoluteInsideRoot(t *testing.T) {
	root := realTempDir(t)
	target := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(target, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := SafeJoin(root, target)
	if err != nil {
		t.Fatalf("absolute path inside root: %v", err)
	}
	if got != target {
		t.Fatalf("got %q, want %q", got, target)
	}
}

func TestSafeJoinRootIsFilesystemRoot(t *testing.T) {
	// filepath.Rel("/", "/etc/passwd") is "etc/passwd", not an escape.
	// A naive root+separator prefix becomes "//" and rejects everything.
	got, err := SafeJoin("/", "etc/passwd")
	if err != nil {
		t.Fatalf("SafeJoin(/, etc/passwd): %v", err)
	}
	if got != "/etc/passwd" && !strings.HasPrefix(got, "/etc/") {
		// EvalSymlinks may resolve /etc/passwd; either form is inside /.
		t.Fatalf("got %q, want a path under /", got)
	}

	if _, err := SafeJoin("/tmp", "/etc/passwd"); err == nil {
		t.Fatal("absolute path outside /tmp must be rejected")
	}
}

func TestSafeJoinEmptyIsRoot(t *testing.T) {
	root := realTempDir(t)
	got, err := SafeJoin(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if got != root {
		t.Fatalf("got %q, want root %q", got, root)
	}
}

func TestSafeJoinRejectsNUL(t *testing.T) {
	root := realTempDir(t)
	if _, err := SafeJoin(root, "foo\x00bar"); err == nil {
		t.Fatal("expected error for NUL in path")
	}
}

// A path whose last component does not exist yet used to skip the symlink
// check, so a write through a linked directory landed outside root.
func TestSafeJoinRejectsNewFileThroughSymlink(t *testing.T) {
	root, outside := realTempDir(t), realTempDir(t)
	links := map[string]string{
		"dir":      outside,
		"dangling": filepath.Join(outside, "created"),
		"loop":     filepath.Join(root, "loop"),
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"dir/new", "dir/a/b/new", "dangling", "dangling/new", "loop", "loop/new"} {
		if got, err := SafeJoin(root, p); err == nil {
			t.Errorf("SafeJoin(%q) = %q, want error", p, got)
		}
	}
}

func TestSafeJoinAllowsNewFileInsideRoot(t *testing.T) {
	root := realTempDir(t)
	if err := os.Mkdir(filepath.Join(root, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"new":        "new",
		"a/b/new":    "a/b/new",
		"link/new":   "real/new",
		"link/x/new": "real/x/new",
	} {
		got, err := SafeJoin(root, in)
		if err != nil || got != filepath.Join(root, filepath.FromSlash(want)) {
			t.Errorf("SafeJoin(%q) = %q, %v", in, got, err)
		}
	}
}

// A root reached through a symlink used to reject every existing file.
func TestSafeJoinSymlinkedRoot(t *testing.T) {
	base := realTempDir(t)
	root := filepath.Join(base, "real")
	link := filepath.Join(base, "link")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"f", "new", filepath.Join(link, "f")} {
		got, err := SafeJoin(link, p)
		if err != nil || got != filepath.Join(root, filepath.Base(p)) {
			t.Errorf("SafeJoin(link, %q) = %q, %v", p, got, err)
		}
	}
}

// A tool may show a returned path to the model, which then sends it back.
func TestSafeJoinAcceptsItsOwnResult(t *testing.T) {
	base := realTempDir(t)
	real, link := filepath.Join(base, "real"), filepath.Join(base, "link")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	first, err := SafeJoin(link, "f")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := SafeJoin(link, first); err != nil || again != first {
		t.Errorf("SafeJoin(link, %q) = %q, %v", first, again, err)
	}
	for _, bad := range []string{"../real/f", base, real + "2/f"} {
		if got, err := SafeJoin(link, bad); err == nil {
			t.Errorf("%q resolved to %q", bad, got)
		}
	}
}

// A path that cannot be checked is refused, not assumed to be safe.
func TestSafeJoinRejectsUnresolvable(t *testing.T) {
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err != nil {
		t.Skip(err)
	}
	for _, p := range []string{"file/child", "loop", "loop/child"} {
		if got, err := SafeJoin(root, p); err == nil {
			t.Errorf("%q resolved to %q", p, got)
		}
	}
}

// The cost of a path must not grow with the square of its length: a tool
// argument may be as long as a whole request.
func TestSafeJoinLongPath(t *testing.T) {
	root := realTempDir(t)
	start := time.Now()
	long := strings.Repeat("a/", 1<<20) + "b"
	if got, err := SafeJoin(root, long); err != nil || got != filepath.Join(root, long) {
		t.Errorf("err = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second { // was hours
		t.Errorf("took %v", d)
	}
}
