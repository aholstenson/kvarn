package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// CommitIdentity is the name and email of a commit author or committer.
type CommitIdentity struct{ Name, Email string }

func (i CommitIdentity) String() string { return i.Name + " <" + i.Email + ">" }

// CommitPolicy is what the host accepts in commits that a guest made.
type CommitPolicy struct {
	// Identity is the only author and committer allowed, unless
	// AllowOtherIdentities is set.
	Identity CommitIdentity
	// AllowSubmoduleChanges accepts commits that add, remove or move a
	// gitlink (a submodule entry, mode 160000).
	AllowSubmoduleChanges bool
	// AllowOtherIdentities accepts any author and committer.
	AllowOtherIdentities bool
}

// CommitViolation is one reason why the host refuses a commit.
type CommitViolation struct{ Commit, Subject, Reason string }

const (
	gitlinkMode = "160000"
	nullMode    = "000000"
	// maxLFSPointerSize is the largest size of a Git LFS pointer file. The
	// LFS specification keeps pointers below 1024 bytes, so a larger blob
	// is never read.
	maxLFSPointerSize = 1024

	// MaxCheckedCommits is the largest number of commits that CheckCommits
	// checks in one range. A guest that makes more commits than this gets a
	// violation and not a check, so that it cannot make the host do an
	// unlimited quantity of work. A real chat stays far below it.
	MaxCheckedCommits = 10000

	// maxHeaderLine limits one header line of a commit that the check reads.
	// An identity line that is longer is not a valid identity.
	maxHeaderLine = 64 << 10
	// maxSubjectBytes limits the subject that a violation shows.
	maxSubjectBytes = 512
	// maxDiffToken limits one header or path of the raw diff output.
	maxDiffToken = 1 << 20
)

// lfsPointerPrefixes are the first bytes of a Git LFS pointer file. The
// second one is the spec URL of early LFS versions, which LFS still reads.
var lfsPointerPrefixes = [][]byte{
	[]byte("version https://git-lfs.github.com/spec/v1"),
	[]byte("version https://hawser.github.com/spec/v1"),
}

// CheckCommits checks every commit reachable from head and not from any of
// exclude against p, and returns the violations, oldest commit first. A nil
// result means that every commit passed.
//
// The checks:
//   - Identity: the author and the committer must equal p.Identity, unless
//     p.AllowOtherIdentities. Each commit must have exactly one author and
//     one committer line, in the form "name <email> date", and a name or an
//     email with a control character is always refused. Thus no tool can read
//     an identity from a commit that is different from the one that is checked.
//   - Gitlinks: a commit must not add, remove or move a gitlink, unless
//     p.AllowSubmoduleChanges.
//   - LFS: a commit must not add or change a blob that is a Git LFS pointer.
//     The LFS objects of such a pointer exist only in the guest, so they
//     would never reach the LFS server.
//
// A commit with one parent is compared with that parent. A merge is compared
// with the combined diff, which lists only the paths whose result differs
// from every parent. Thus a merge that brings in a gitlink move from its other
// parent is not a violation, but a merge whose result is a new value is.
//
// A range of more than MaxCheckedCommits commits is not checked: the result
// is one violation on head that tells the guest to make fewer commits. It is
// a violation and not an error, because the guest caused it and can correct
// it, and because a caller that only looks at violations must refuse it too.
func CheckCommits(ctx context.Context, repoDir, head string, exclude []string, p CommitPolicy) ([]CommitViolation, error) {
	if !p.AllowOtherIdentities && (p.Identity.Name == "" || p.Identity.Email == "") {
		return nil, errors.New("commit identity is required when other identities are not allowed")
	}
	headOID, oids, err := listCommitIDs(ctx, repoDir, head, exclude, MaxCheckedCommits+1)
	if err != nil {
		return nil, err
	}
	if len(oids) == 0 {
		return nil, nil
	}
	if len(oids) > MaxCheckedCommits {
		infos, err := readCommits(ctx, repoDir, []string{headOID})
		if err != nil {
			return nil, err
		}
		return []CommitViolation{{
			Commit:  headOID,
			Subject: infos[0].subject,
			Reason: fmt.Sprintf("the range has more than %d new commits, which is more than the host checks; "+
				"combine them into fewer commits", MaxCheckedCommits),
		}}, nil
	}

	commits, err := readCommits(ctx, repoDir, oids)
	if err != nil {
		return nil, err
	}
	index := make(map[string]int, len(commits))
	perCommit := make([][]CommitViolation, len(commits))
	for i, c := range commits {
		index[c.oid] = i
		v := func(reason string) {
			perCommit[i] = append(perCommit[i], CommitViolation{Commit: c.oid, Subject: c.subject, Reason: reason})
		}
		if len(c.identityProblems) > 0 {
			for _, reason := range c.identityProblems {
				v(reason)
			}
			continue
		}
		if !p.AllowOtherIdentities {
			if c.author != p.Identity {
				v(fmt.Sprintf("the author is %q, not %q", c.author.String(), p.Identity.String()))
			}
			if c.committer != p.Identity {
				v(fmt.Sprintf("the committer is %q, not %q", c.committer.String(), p.Identity.String()))
			}
		}
	}

	var candidates []lfsCandidate
	err = commitChanges(ctx, repoDir, oids, func(oid string, e treeChange) error {
		i, ok := index[oid]
		if !ok {
			return fmt.Errorf("the diff names commit %s, which is not in the range", oid)
		}
		if !p.AllowSubmoduleChanges {
			if reason := gitlinkChange(e); reason != "" {
				c := commits[i]
				perCommit[i] = append(perCommit[i], CommitViolation{Commit: c.oid, Subject: c.subject, Reason: reason})
			}
		}
		if e.resultMode == "100644" || e.resultMode == "100755" {
			candidates = append(candidates, lfsCandidate{commit: i, blob: e.resultOID, path: e.path})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	pointers, err := lfsPointers(ctx, repoDir, candidates)
	if err != nil {
		return nil, err
	}
	for _, cand := range candidates {
		if pointers[cand.blob] {
			c := commits[cand.commit]
			perCommit[cand.commit] = append(perCommit[cand.commit], CommitViolation{
				Commit:  c.oid,
				Subject: c.subject,
				Reason:  fmt.Sprintf("%q is a Git LFS pointer; Git LFS is not supported", cand.path),
			})
		}
	}

	var out []CommitViolation
	for _, vs := range perCommit {
		out = append(out, vs...)
	}
	return out, nil
}

type commitInfo struct {
	oid       string
	author    CommitIdentity
	committer CommitIdentity
	subject   string
	// identityProblems are the reasons why the author or the committer of
	// the commit cannot be read without doubt. When there are any, author
	// and committer are not used.
	identityProblems []string
}

// listCommitIDs resolves head and returns at most limit commits in head and
// not in exclude, oldest first. When the range has more than limit commits,
// the result holds the newest limit of them.
func listCommitIDs(ctx context.Context, repoDir, head string, exclude []string, limit int) (string, []string, error) {
	headOID, err := resolveCommit(ctx, repoDir, head)
	if err != nil {
		return "", nil, fmt.Errorf("resolve %q: %w", head, err)
	}
	// Every revision is resolved to an object id first, so that it can go in
	// Flags: a "^" in front of an operand after --end-of-options is a ref
	// name, not an exclusion.
	flags := []string{"--max-count=" + strconv.Itoa(limit), headOID}
	for _, ex := range exclude {
		oid, err := resolveCommit(ctx, repoDir, ex)
		if err != nil {
			return "", nil, fmt.Errorf("resolve %q: %w", ex, err)
		}
		flags = append(flags, "^"+oid)
	}
	out, err := Run(ctx, Cmd{
		Dir: repoDir,
		// Replace refs could show a commit other than the one that is pushed.
		Env:   []string{"GIT_NO_REPLACE_OBJECTS=1"},
		Sub:   "rev-list",
		Flags: flags,
	})
	if err != nil {
		return "", nil, fmt.Errorf("list commits: %w", err)
	}
	// rev-list applies --max-count before --reverse would, so the order is
	// reversed here, to keep the newest commits when the range is too long.
	lines := strings.Fields(out)
	oids := make([]string, 0, len(lines))
	for i := len(lines) - 1; i >= 0; i-- {
		if !isObjectID(lines[i]) {
			return "", nil, fmt.Errorf("unexpected rev-list line %q", lines[i])
		}
		oids = append(oids, lines[i])
	}
	return headOID, oids, nil
}

// readCommits reads the raw objects of oids, in that order. The author and
// the committer come from the header lines of each object, and not from a
// formatted log, because a field of a formatted record can hold the separator
// of the format and move the fields after it.
func readCommits(ctx context.Context, repoDir string, oids []string) ([]commitInfo, error) {
	commits := make([]commitInfo, 0, len(oids))
	err := streamRun(ctx, Cmd{
		Dir:   repoDir,
		Env:   []string{"GIT_NO_REPLACE_OBJECTS=1"},
		Sub:   "cat-file",
		Flags: []string{"--batch"},
		Stdin: strings.Join(oids, "\n") + "\n",
	}, func(r *bufio.Reader) error {
		for _, want := range oids {
			c, err := readCommitObject(r, want)
			if err != nil {
				return err
			}
			commits = append(commits, c)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read commits: %w", err)
	}
	return commits, nil
}

// readCommitObject reads one `cat-file --batch` entry, which must be the
// commit want, and parses it.
func readCommitObject(r *bufio.Reader, want string) (commitInfo, error) {
	line, long, err := readLine(r, 256)
	if err != nil {
		return commitInfo{}, err
	}
	f := strings.Fields(string(line))
	if long || len(f) != 3 || f[0] != want || f[1] != "commit" {
		return commitInfo{}, fmt.Errorf("object %s is not a commit: %q", want, line)
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil || size < 0 {
		return commitInfo{}, fmt.Errorf("unexpected object header %q", line)
	}

	body := &io.LimitedReader{R: r, N: size}
	c := parseCommit(bufio.NewReader(body))
	c.oid = want
	// The rest of the object, after the part that the parser needed, and
	// the newline that ends each entry.
	if _, err := io.Copy(io.Discard, body); err != nil {
		return commitInfo{}, err
	}
	if body.N != 0 {
		return commitInfo{}, fmt.Errorf("commit %s is shorter than its size", want)
	}
	b, err := r.ReadByte()
	if err != nil {
		return commitInfo{}, err
	}
	if b != '\n' {
		return commitInfo{}, fmt.Errorf("commit %s does not end as expected", want)
	}
	return c, nil
}

// parseCommit reads a raw commit object from r. It reads the header and the
// first paragraph of the message; the caller discards the rest.
func parseCommit(r *bufio.Reader) commitInfo {
	var (
		c                      commitInfo
		authors, committers    int
		authorLine, commitLine []byte
		authorLong, commitLong bool
	)
	for {
		line, long, err := readLine(r, maxHeaderLine)
		if err != nil || len(line) == 0 && !long {
			// The end of the object, or the empty line before the message.
			break
		}
		key, _, _ := bytes.Cut(line, []byte(" "))
		switch string(key) {
		case "author":
			authors++
			authorLine, authorLong = line[len("author "):], long
		case "committer":
			committers++
			commitLine, commitLong = line[len("committer "):], long
		}
	}

	c.subject = readSubject(r)

	check := func(role string, count int, line []byte, long bool) CommitIdentity {
		switch {
		case count == 0:
			c.identityProblems = append(c.identityProblems, fmt.Sprintf("the commit has no %s", role))
		case count > 1:
			c.identityProblems = append(c.identityProblems, fmt.Sprintf("the commit has more than one %s", role))
		case long:
			c.identityProblems = append(c.identityProblems, fmt.Sprintf("the %s line is too long", role))
		default:
			id, problem := parseIdent(line)
			if problem != "" {
				c.identityProblems = append(c.identityProblems, fmt.Sprintf("the %s %s", role, problem))
			}
			return id
		}
		return CommitIdentity{}
	}
	c.author = check("author", authors, authorLine, authorLong)
	c.committer = check("committer", committers, commitLine, commitLong)
	return c
}

// parseIdent splits an identity header value, "name <email> date". It
// returns a problem when the value does not have exactly one "<" and one ">"
// in that order, or when the name or the email has a control character. git
// writes every identity in that form, so a strict parse refuses only a
// commit that was made by hand, and leaves no doubt about which part is the
// name and which is the email.
func parseIdent(v []byte) (CommitIdentity, string) {
	s := string(v)
	if strings.Count(s, "<") != 1 || strings.Count(s, ">") != 1 {
		return CommitIdentity{}, "is not in the form \"name <email> date\""
	}
	name, rest, _ := strings.Cut(s, "<")
	email, _, ok := strings.Cut(rest, ">")
	if !ok || !strings.HasSuffix(name, " ") {
		return CommitIdentity{}, "is not in the form \"name <email> date\""
	}
	id := CommitIdentity{Name: strings.TrimSuffix(name, " "), Email: email}
	if hasControl(id.Name) || hasControl(id.Email) {
		return CommitIdentity{}, "has a control character in its name or email"
	}
	return id, ""
}

func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// readSubject reads the subject the way git shows it: the first paragraph of
// the message, lines joined with a space. The result is cut at
// maxSubjectBytes and made valid UTF-8, because it goes into messages for
// people and into protobuf strings.
func readSubject(r *bufio.Reader) string {
	var sb strings.Builder
	for sb.Len() < maxSubjectBytes {
		line, _, err := readLine(r, maxSubjectBytes)
		if err != nil {
			break
		}
		text := strings.TrimSpace(string(line))
		if text == "" {
			if sb.Len() > 0 {
				break
			}
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(text)
	}
	s := sb.String()
	if len(s) > maxSubjectBytes {
		s = s[:maxSubjectBytes]
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// readLine reads one line without its newline. A line that is longer than
// max is cut at max, the rest of it is discarded, and long is true. At the
// end of the input after the last line, err is io.EOF.
func readLine(r *bufio.Reader, max int) (line []byte, long bool, err error) {
	return readUntil(r, '\n', max)
}

// readUntil reads up to delim, without it, like readLine.
func readUntil(r *bufio.Reader, delim byte, max int) ([]byte, bool, error) {
	var out []byte
	long := false
	for {
		chunk, err := r.ReadSlice(delim)
		data := chunk
		if err == nil {
			data = chunk[:len(chunk)-1]
		}
		if room := max - len(out); room > 0 {
			if len(data) > room {
				out = append(out, data[:room]...)
				long = true
			} else {
				out = append(out, data...)
			}
		} else if len(data) > 0 {
			long = true
		}
		switch {
		case err == nil:
			return out, long, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && (len(out) > 0 || long):
			return out, long, nil
		default:
			return nil, false, err
		}
	}
}

// streamRun runs c and gives its standard output to parse while it runs, so
// that the output is never held whole. parse must read until the end of
// the output, or return an error, which stops the command.
func streamRun(ctx context.Context, c Cmd, parse func(r *bufio.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	c.Stdout = pw
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, c)
		_ = pw.CloseWithError(err) // nil gives the reader io.EOF
		done <- err
	}()

	perr := parse(bufio.NewReader(pr))
	if perr == nil {
		// More output than parse expected is an error of the command.
		if n, _ := io.Copy(io.Discard, pr); n > 0 {
			perr = errors.New("unexpected output after the end")
		}
	}
	if perr != nil {
		cancel()
		_ = pr.CloseWithError(perr)
	}
	runErr := <-done
	switch {
	case runErr != nil && (perr == nil || errors.Is(perr, runErr)):
		return runErr
	case perr != nil:
		return perr
	}
	return nil
}

// treeChange is one path of a raw diff. For a merge, parentModes has one mode
// per parent.
type treeChange struct {
	parentModes []string
	resultMode  string
	resultOID   string
	path        string
}

// commitChanges calls fn for each path that a commit of oids changes: against
// its parent, or for a merge, the paths whose result differs from every
// parent. One diff-tree process reads all the commits, so the number of
// processes does not grow with the number of commits.
func commitChanges(ctx context.Context, repoDir string, oids []string, fn func(oid string, e treeChange) error) error {
	err := streamRun(ctx, Cmd{
		Dir: repoDir,
		Env: []string{"GIT_NO_REPLACE_OBJECTS=1"},
		Sub: "diff-tree",
		// -c changes only how a merge is shown: a commit with one parent
		// gets its usual diff.
		Flags: []string{
			"--stdin", "-r", "--root", "-c", "--raw", "-z", "--no-renames",
			"--ignore-submodules=none",
		},
		Stdin: strings.Join(oids, "\n") + "\n",
	}, func(r *bufio.Reader) error {
		return parseRawDiff(r, fn)
	})
	if err != nil {
		return fmt.Errorf("diff commits: %w", err)
	}
	return nil
}

// parseRawDiff reads `diff-tree --stdin --raw -z` output, plain or combined.
// Each commit with changes starts with its object id, ended by NUL. Each
// entry is a header and a path, each ended by NUL. The header starts with one
// colon per parent, then holds a mode per parent and the result mode, an
// object id per parent and the result object id, and the status.
func parseRawDiff(r *bufio.Reader, fn func(oid string, e treeChange) error) error {
	commit := ""
	for {
		tok, long, err := readUntil(r, 0, maxDiffToken)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if long {
			return errors.New("raw diff entry is too long")
		}
		header := strings.TrimPrefix(string(tok), "\n")
		if header == "" {
			continue
		}
		if !strings.HasPrefix(header, ":") {
			if !isObjectID(header) {
				return fmt.Errorf("unexpected raw diff entry %q", header)
			}
			commit = header
			continue
		}
		if commit == "" {
			return fmt.Errorf("raw diff entry %q comes before a commit", header)
		}
		path, long, err := readUntil(r, 0, maxDiffToken)
		if err != nil {
			return fmt.Errorf("raw diff entry %q has no path: %w", header, err)
		}
		if long {
			return errors.New("raw diff path is too long")
		}

		colons := len(header) - len(strings.TrimLeft(header, ":"))
		fields := strings.Fields(header[colons:])
		if len(fields) != 2*(colons+1)+1 {
			return fmt.Errorf("unexpected raw diff entry %q", header)
		}
		modes := fields[:colons+1]
		oids := fields[colons+1 : 2*(colons+1)]
		for _, oid := range oids {
			if !isObjectID(oid) {
				return fmt.Errorf("raw diff entry %q has an abbreviated object id", header)
			}
		}
		if err := fn(commit, treeChange{
			parentModes: modes[:colons],
			resultMode:  modes[colons],
			resultOID:   oids[colons],
			path:        string(path),
		}); err != nil {
			return err
		}
	}
}

// gitlinkChange returns why e changes a gitlink, or "" when it does not.
func gitlinkChange(e treeChange) string {
	inParent := false
	inAllParents := true
	for _, m := range e.parentModes {
		if m == gitlinkMode {
			inParent = true
		} else {
			inAllParents = false
		}
	}
	inResult := e.resultMode == gitlinkMode
	switch {
	case inResult && !inParent:
		return fmt.Sprintf("adds the submodule %q", e.path)
	case inResult:
		return fmt.Sprintf("moves the submodule %q", e.path)
	case inParent && e.resultMode == nullMode && inAllParents:
		return fmt.Sprintf("removes the submodule %q", e.path)
	case inParent:
		return fmt.Sprintf("replaces the submodule %q", e.path)
	}
	return ""
}

type lfsCandidate struct {
	commit int
	blob   string
	path   string
}

// lfsPointers returns the blobs among candidates that are Git LFS pointers.
// It reads the sizes of all blobs first and the content of the small ones
// only, so a large file is never read.
func lfsPointers(ctx context.Context, repoDir string, candidates []lfsCandidate) (map[string]bool, error) {
	seen := map[string]bool{}
	var blobs []string
	for _, c := range candidates {
		if !seen[c.blob] {
			seen[c.blob] = true
			blobs = append(blobs, c.blob)
		}
	}
	if len(blobs) == 0 {
		return nil, nil
	}

	sizes, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Sub:   "cat-file",
		Flags: []string{"--batch-check=%(objectname) %(objecttype) %(objectsize)"},
		Stdin: strings.Join(blobs, "\n") + "\n",
	})
	if err != nil {
		return nil, fmt.Errorf("read blob sizes: %w", err)
	}
	var small []string
	for _, line := range strings.Split(strings.TrimSpace(sizes), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "blob" {
			return nil, fmt.Errorf("unexpected blob info %q", line)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("unexpected blob info %q", line)
		}
		if size < maxLFSPointerSize {
			small = append(small, f[0])
		}
	}
	if len(small) == 0 {
		return nil, nil
	}

	var content bytes.Buffer
	if _, err := Run(ctx, Cmd{
		Dir:    repoDir,
		Sub:    "cat-file",
		Flags:  []string{"--batch"},
		Stdin:  strings.Join(small, "\n") + "\n",
		Stdout: &content,
	}); err != nil {
		return nil, fmt.Errorf("read blobs: %w", err)
	}

	pointers := map[string]bool{}
	r := bufio.NewReader(&content)
	for range small {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("read blobs: %w", err)
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("unexpected blob header %q", line)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || size < 0 || size >= maxLFSPointerSize {
			return nil, fmt.Errorf("unexpected blob header %q", line)
		}
		data := make([]byte, size+1) // the content and its trailing newline
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, fmt.Errorf("read blob %s: %w", f[0], err)
		}
		for _, prefix := range lfsPointerPrefixes {
			if bytes.HasPrefix(data[:size], prefix) {
				pointers[f[0]] = true
			}
		}
	}
	return pointers, nil
}
