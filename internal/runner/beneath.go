package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
)

// beneath is a file the agent's file tools name, opened inside its working
// directory.
//
// The runner is root and the agent is not, so a path check on the spelling
// alone is not enough: the agent can create a symlink in the workspace that
// points anywhere, and a root read or write through it would reach files the
// agent's own user cannot. Every access therefore goes through an os.Root,
// which refuses a path that leaves the directory by any route, symlinks
// included, and checks each component as it opens it, so a symlink swapped in
// during the access cannot take it outside either.
type beneath struct {
	root *os.Root
	// dir is the working directory with its symlinks resolved.
	dir string
	// rel is the path relative to dir.
	rel string
	// resolved is dir joined with rel. It names the file for locking and for
	// ownership decisions; it is never opened.
	resolved string
}

// openBeneath checks path the same way safePath does and opens the working
// directory as a root for it. The caller closes it.
func openBeneath(workingDir, path string) (*beneath, error) {
	dir, joined, err := resolveBeneath(workingDir, path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(dir, joined)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &beneath{root: root, dir: dir, rel: rel, resolved: joined}, nil
}

func (b *beneath) Close() error {
	return b.root.Close()
}

// fileError turns an error from a file tool's access into the error reported
// for path.
func fileError(err error, path string) error {
	var ae *AnchoredError
	switch {
	case errors.As(err, &ae):
		return ae.toConnectError()
	case errors.Is(err, os.ErrNotExist):
		return connect.Errorf(connect.CodeNotFound, "file not found: %s", path)
	case isPathEscape(err):
		return connect.Errorf(connect.CodeInvalidArgument,
			"path %s leads outside the working directory through a symlink, or through a symlink with an absolute target; use exec_command for it", path)
	default:
		return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
}

// isPathEscape reports whether err is os.Root refusing a path that leaves the
// root. The os package has no exported value for this error, so its text is
// matched; beneath_internal_test.go fails if that text changes.
func isPathEscape(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}

// chownBeneath is chownToKvarn for a file reached through b. Each change goes
// through the root and does not follow a symlink, so it cannot reown a file
// outside the working directory. createdDir is relative to b.dir, and an
// empty string when the caller created no directory.
func (h *Handler) chownBeneath(b *beneath, createdDir string) {
	if h.kvarnCred == nil || !isUnderKvarnHome(b.resolved) {
		return
	}
	uid, gid := h.kvarnCred.chownIDs()
	_ = b.root.Lchown(b.rel, uid, gid)
	if createdDir == "" {
		return
	}
	for d := createdDir; isUnderKvarnHome(filepath.Join(b.dir, d)); d = filepath.Dir(d) {
		_ = b.root.Lchown(d, uid, gid)
		if d == "." {
			break
		}
	}
}
