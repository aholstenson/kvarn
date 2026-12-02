package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// TreeFile is one file of a commit, read by path.
type TreeFile struct {
	// Exists is false when the commit has no file at the path, or has a
	// directory there. The other fields are then empty.
	Exists bool
	// Mode is the git mode of the entry: one of 100644, 100755, 120000 (a
	// symlink, whose content is the link target) or 160000 (a submodule, whose
	// content is the commit it points to).
	Mode string
	// Size is the full size of the content in bytes.
	Size int64
	// Content is the content, cut at the limit.
	Content []byte
	// Truncated is set when Content is shorter than Size.
	Truncated bool
}

// TreeOf returns the hash of the tree a commit records. Two commits with the
// same content have the same tree, whatever their history.
func TreeOf(ctx context.Context, repoDir, rev string) (string, error) {
	oid, err := resolveCommit(ctx, repoDir, rev)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", rev, err)
	}
	out, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "rev-parse",
		Flags:    []string{"--verify", "--quiet"},
		Operands: []string{oid + "^{tree}"},
	})
	if err != nil {
		return "", fmt.Errorf("resolve the tree of %s: %w", oid, err)
	}
	tree := strings.TrimSpace(out)
	if !isObjectID(tree) {
		return "", fmt.Errorf("the tree of %s is %q, want an object id", oid, tree)
	}
	return tree, nil
}

// ReadTreeFile reads the file at path in the commit rev, with at most maxBytes
// of its content. path is relative to the repository root. The entry comes
// from the commit's tree, so a symlink gives its target and is never
// followed.
func ReadTreeFile(ctx context.Context, repoDir, rev, path string, maxBytes int) (TreeFile, error) {
	if path == "" {
		return TreeFile{}, errors.New("path is required")
	}
	oid, err := resolveCommit(ctx, repoDir, rev)
	if err != nil {
		return TreeFile{}, fmt.Errorf("resolve %q: %w", rev, err)
	}
	// The path is matched literally: a name with a "*" or a ":" in it is a
	// file name here, never a pattern.
	out, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Env:      []string{"GIT_LITERAL_PATHSPECS=1"},
		Sub:      "ls-tree",
		Flags:    []string{"--full-tree", "-z"},
		Operands: []string{oid, path},
	})
	if err != nil {
		return TreeFile{}, fmt.Errorf("look up %s: %w", path, err)
	}
	mode, typ, object, found, err := findTreeEntry(out, path)
	if err != nil || !found {
		return TreeFile{}, err
	}
	switch {
	case mode == "160000":
		return TreeFile{Exists: true, Mode: mode, Size: int64(len(object)), Content: []byte(object)}, nil
	case typ != "blob":
		return TreeFile{}, nil
	}

	sizeOut, err := Run(ctx, Cmd{Dir: repoDir, Sub: "cat-file", Flags: []string{"-s"}, Operands: []string{object}})
	if err != nil {
		return TreeFile{}, fmt.Errorf("read the size of %s: %w", path, err)
	}
	var size int64
	if _, err := fmt.Sscanf(strings.TrimSpace(sizeOut), "%d", &size); err != nil {
		return TreeFile{}, fmt.Errorf("read the size of %s: unexpected %q", path, sizeOut)
	}
	buf := &cappedBuffer{max: max(maxBytes, 0)}
	_, err = Run(ctx, Cmd{Dir: repoDir, Sub: "cat-file", Flags: []string{"blob"}, Operands: []string{object}, Stdout: buf})
	// A full buffer stops git on purpose, so the error that follows is the
	// cut and not a failure.
	if err != nil && !buf.full {
		return TreeFile{}, fmt.Errorf("read %s: %w", path, err)
	}
	content := buf.buf.Bytes()
	return TreeFile{
		Exists:    true,
		Mode:      mode,
		Size:      size,
		Content:   content,
		Truncated: int64(len(content)) < size,
	}, nil
}

// findTreeEntry finds the record for path in `git ls-tree -z` output.
func findTreeEntry(output, path string) (mode, typ, object string, found bool, err error) {
	for _, record := range strings.Split(output, "\x00") {
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		parts := strings.Fields(meta)
		if !ok || len(parts) != 3 {
			return "", "", "", false, fmt.Errorf("malformed git ls-tree record %q", record)
		}
		if name == path {
			return parts[0], parts[1], parts[2], true, nil
		}
	}
	return "", "", "", false, nil
}
