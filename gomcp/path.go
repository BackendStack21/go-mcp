package gomcp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// SafeJoin resolves userPath against root and returns an absolute path that
// is guaranteed to stay inside root. Path traversal (`..`), absolute inputs
// outside root, and symlink escapes are rejected. Empty userPath names the
// root itself. The final components may not exist yet (create-a-file), but
// every component that does exist is resolved, and a dangling symlink is
// rejected because creating through it would write to its target.
//
// The returned path has symlinks resolved, including any in root itself.
//
// Use this when a tool argument is a filesystem path supplied by a model.
//
// SafeJoin is a check, not an open: a concurrent writer can still replace a
// path component between this call and a later os.Open. When other processes
// can write to the tree, use os.OpenRoot instead, which has no such window.
// Prefer it on Windows too, where directory junctions are not resolved here.
func SafeJoin(root, userPath string) (string, error) {
	if strings.ContainsRune(userPath, 0) {
		return "", fmt.Errorf("invalid path")
	}

	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		abs, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		root = abs
	}

	var cleaned string
	switch {
	case userPath == "":
		cleaned = root
	case filepath.IsAbs(userPath):
		// Keep the caller's absolute path only when it already sits
		// inside root. Do not Join() it — on Unix Join(root, "/etc/passwd")
		// becomes root+"/etc/passwd" and would hide the intent.
		cleaned = filepath.Clean(userPath)
	default:
		cleaned = filepath.Clean(filepath.Join(root, userPath))
	}

	realRoot, err := resolveExisting(root)
	if err != nil {
		return "", fmt.Errorf("resolve root directory: %w", err)
	}
	// An absolute path may also start from the resolved root, which is what
	// an earlier SafeJoin returned.
	if underRoot(root, cleaned) != nil && !(filepath.IsAbs(userPath) && underRoot(realRoot, cleaned) == nil) {
		return "", fmt.Errorf("path escapes root directory: %s", clip(userPath))
	}
	// Compare fully resolved paths, so neither a link planted inside root nor
	// a root that is itself reached through a link confuses the check.
	resolved, err := resolveExisting(cleaned)
	if err != nil {
		return "", fmt.Errorf("cannot resolve path: %s", clip(userPath))
	}
	if err := underRoot(realRoot, resolved); err != nil {
		return "", fmt.Errorf("path escapes root directory: %s", clip(userPath))
	}
	return resolved, nil
}

// resolveExisting resolves symlinks in the longest existing prefix of path,
// which must be clean and absolute, and appends the components that do not
// exist yet. Any failure other than "does not exist" is an error: a path that
// cannot be checked is not safe.
//
// It walks forward and stops at the first missing component, so the work is
// bounded by what exists on disk, not by the length of a hostile path.
func resolveExisting(path string) (string, error) {
	sep := string(os.PathSeparator)
	volume := filepath.VolumeName(path)
	existing := volume + sep
	rest := strings.TrimLeft(path[len(volume):], sep) // a bare UNC share has no separator
	for rest != "" {
		name, tail, _ := strings.Cut(rest, sep)
		next := filepath.Join(existing, name)
		if _, err := os.Lstat(next); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			return "", err
		}
		existing, rest = next, tail
	}
	// The prefix passed Lstat, so if it "does not exist" now, it ends in a
	// dangling symlink. That is an error like any other.
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, rest), nil
}

func underRoot(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return errEscapesRoot
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return errEscapesRoot
	}
	return nil
}

var errEscapesRoot = fmt.Errorf("path escapes root")
