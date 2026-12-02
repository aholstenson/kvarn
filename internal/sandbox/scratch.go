package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
)

// ScratchReader reads files from the scratch directory of a running VM, for a
// person who wants to see what the agent wrote there. The scratch directory is
// not part of the workspace, so no checkpoint has a copy: only the VM does.
type ScratchReader interface {
	// ReadScratchFile reads the file at rel, a path relative to the scratch
	// directory that ScratchRelPath accepts, with its content cut at maxBytes.
	// It returns ErrOutsideScratch when rel resolves to a place outside the
	// scratch directory.
	ReadScratchFile(ctx context.Context, rel string, maxBytes int) (ScratchFile, error)
}

// ScratchFile is one file read from the scratch directory.
type ScratchFile struct {
	// Exists is false when there is no regular file at the path: it does not
	// exist, or it is a directory or a special file. The other fields are
	// then empty.
	Exists bool
	// Executable is set when the file has an execute bit for its reader.
	Executable bool
	// Size is the full size of the content in bytes.
	Size int64
	// Content is the content, cut at the limit.
	Content []byte
	// Truncated is set when Content is shorter than Size.
	Truncated bool
}

// ErrOutsideScratch is the error ReadScratchFile returns for a path that a
// symlink takes out of the scratch directory.
var ErrOutsideScratch = errors.New("the path leads outside the scratch directory")

// ErrInvalidScratchPath is the error ScratchRelPath returns.
var ErrInvalidScratchPath = errors.New("invalid scratch path")

// ScratchRelPath turns a path a client gives for a scratch file into a path
// relative to ScratchDir. It accepts the relative path and also the absolute
// path in the guest, because the agent names its scratch files by their
// absolute path and a person copies what the agent wrote.
func ScratchRelPath(p string) (string, error) {
	rel := p
	if strings.HasPrefix(p, ScratchDir+"/") {
		rel = strings.TrimPrefix(p, ScratchDir+"/")
	}
	if problem := relPathProblem(rel, "the scratch directory"); problem != "" {
		return "", fmt.Errorf("%w: %s", ErrInvalidScratchPath, problem)
	}
	return rel, nil
}

// scratchMarker starts the line that reports what the read found. A login
// shell can print before the script does, and base64 never contains a space
// or a "-", so the last marker in the output is the one the script printed.
const scratchMarker = "kvarn-scratch "

// scratchReadScript resolves $1/$2 and prints a report line, then at most $3
// bytes of the file as base64. The content goes through base64 because the
// runner reports output as text and replaces bytes that are not UTF-8.
//
// The path is resolved before it is checked, so a symlink anywhere in it is
// followed and its target must also be inside the scratch directory. Only a
// regular file is read: a FIFO would block the read until it times out.
// realpath is called without options because BSD and GNU share none that
// help here; both fail on a missing directory part, and GNU accepts a missing
// last part, which the -f test then reports as missing.
const scratchReadScript = `root=$(realpath "$1" 2>/dev/null) || { echo "kvarn-scratch missing"; exit 0; }
real=$(realpath "$1/$2" 2>/dev/null) || { echo "kvarn-scratch missing"; exit 0; }
case $real in
"$root"/*) ;;
"$root") echo "kvarn-scratch missing"; exit 0 ;;
*) echo "kvarn-scratch outside"; exit 0 ;;
esac
if [ ! -f "$real" ]; then echo "kvarn-scratch missing"; exit 0; fi
if [ ! -r "$real" ]; then echo "$2 is not readable" >&2; exit 2; fi
x=-
if [ -x "$real" ]; then x=x; fi
size=$(wc -c < "$real") || exit 2
echo "kvarn-scratch file $size $x"
head -c "$3" < "$real" | base64`

// scratchReadTimeout bounds the read in the guest, in seconds. Reading and
// encoding the largest file a client may ask for takes well under a second.
const scratchReadTimeout = 60

// ReadScratchFile reads the file at rel below scratchDir in the guest. See
// ScratchReader.
//
// The command runs as the unprivileged user, the same as the agent's own
// commands, so a read sees exactly the files the agent could read.
func ReadScratchFile(ctx context.Context, runner RunnerProxy, scratchDir, rel string, maxBytes int) (ScratchFile, error) {
	if problem := relPathProblem(rel, "the scratch directory"); problem != "" {
		return ScratchFile{}, fmt.Errorf("%w: %s", ErrInvalidScratchPath, problem)
	}
	maxBytes = max(maxBytes, 0)

	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", scratchReadScript, "sh", scratchDir, rel, strconv.Itoa(maxBytes)},
		TimeoutSeconds: scratchReadTimeout,
	})
	if err != nil {
		return ScratchFile{}, fmt.Errorf("read %s: %w", rel, err)
	}
	if resp.ExitCode != 0 {
		return ScratchFile{}, fmt.Errorf("read %s failed (exit %d): %s", rel, resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	return parseScratchRead(rel, resp.Stdout)
}

// parseScratchRead reads the output of scratchReadScript.
func parseScratchRead(rel, out string) (ScratchFile, error) {
	i := strings.LastIndex(out, scratchMarker)
	if i < 0 {
		return ScratchFile{}, fmt.Errorf("read %s: no report in the output", rel)
	}
	header, encoded, _ := strings.Cut(out[i+len(scratchMarker):], "\n")
	fields := strings.Fields(header)
	if len(fields) == 0 {
		return ScratchFile{}, fmt.Errorf("read %s: empty report", rel)
	}
	switch fields[0] {
	case "missing":
		return ScratchFile{}, nil
	case "outside":
		return ScratchFile{}, fmt.Errorf("read %s: %w", rel, ErrOutsideScratch)
	case "file":
	default:
		return ScratchFile{}, fmt.Errorf("read %s: unexpected report %q", rel, header)
	}
	if len(fields) != 3 {
		return ScratchFile{}, fmt.Errorf("read %s: unexpected report %q", rel, header)
	}
	size, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return ScratchFile{}, fmt.Errorf("read %s: unexpected size %q", rel, fields[1])
	}
	content, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(encoded), ""))
	if err != nil {
		return ScratchFile{}, fmt.Errorf("read %s: decode the content: %w", rel, err)
	}
	return ScratchFile{
		Exists:     true,
		Executable: fields[2] == "x",
		Size:       size,
		Content:    content,
		Truncated:  int64(len(content)) < size,
	}, nil
}

// ReadScratchFile reads one file of the VM's scratch directory. See
// ScratchReader.
func (s *Session) ReadScratchFile(ctx context.Context, rel string, maxBytes int) (ScratchFile, error) {
	runner := s.BareRunner()
	if runner == nil {
		return ScratchFile{}, ErrRunnerDisconnected
	}
	return ReadScratchFile(ctx, runner, ScratchDir, rel, maxBytes)
}

var _ ScratchReader = (*Session)(nil)
