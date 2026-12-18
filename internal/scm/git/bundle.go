package git

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxBundleHeader limits the text header of a bundle. The header names one
// line per ref and per prerequisite, so a real bundle stays far below it. The
// limit keeps a corrupt or hostile file from making the host read a whole
// pack as one header line.
const maxBundleHeader = 16 << 20

const (
	// maxBundleRefs limits the refs of a bundle when the caller gives no
	// allowed refs. A bundle from a guest names one ref per branch that the
	// host takes, so a real bundle has a few.
	maxBundleRefs = 1000
	// maxBundlePrerequisites limits the prerequisite commits of a bundle.
	// git checks that the host has each one, so the limit keeps that work
	// small. A real bundle names a few commits of the host as its base.
	maxBundlePrerequisites = 10000
	// bundleAllocLimit is GIT_ALLOC_LIMIT for each git command that reads a
	// bundle: git refuses to allocate more memory than this in one block. A
	// pack is small on disk, but a delta in it can describe an object of any
	// size, so without the limit a small bundle could make the host allocate
	// gigabytes. 512 MiB is the default core.bigFileThreshold: git streams a
	// blob above that size and does not hold it in memory, so only an object
	// that a delta makes larger than 512 MiB is refused.
	bundleAllocLimit = 512 << 20
)

// BundleOption changes what VerifyBundle and FetchBundle accept.
type BundleOption func(*bundleOptions)

type bundleOptions struct {
	// allowedRefs is the set of ref names that the bundle may hold. Nil
	// accepts any ref name.
	allowedRefs map[string]bool
}

// AllowRefs accepts a bundle only when each ref that it names is one of
// refs (full ref names, such as "refs/heads/main"). The bundle does not have
// to name all of them. Without this option, a bundle can name any refs, up
// to a fixed number.
func AllowRefs(refs ...string) BundleOption {
	return func(o *bundleOptions) {
		o.allowedRefs = make(map[string]bool, len(refs))
		for _, r := range refs {
			o.allowedRefs[r] = true
		}
	}
}

func bundleOpts(opts []BundleOption) bundleOptions {
	var o bundleOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// bundleEnv is the environment of each git command that reads a bundle.
func bundleEnv() []string {
	return []string{"GIT_ALLOC_LIMIT=" + strconv.Itoa(bundleAllocLimit)}
}

// bundleHeader is the text part of a git bundle file.
type bundleHeader struct {
	// packOffset is the byte offset where the pack data starts.
	packOffset int64
}

// VerifyBundle checks that bundlePath is a git bundle that repoDir can take:
// the header is a format the host supports, and repoDir holds every
// prerequisite commit. A bundle from a guest is untrusted, so the orchestrator
// calls this before it fetches anything from one.
//
// The header must have no more than a fixed number of refs and prerequisites,
// and no ref name two times. With AllowRefs, each ref must be an allowed one.
func VerifyBundle(ctx context.Context, repoDir, bundlePath string, opts ...BundleOption) error {
	path, err := absBundlePath(bundlePath)
	if err != nil {
		return err
	}
	if _, err := readBundleHeader(path, bundleOpts(opts)); err != nil {
		return err
	}
	// The path goes in Flags and not in Operands because it is absolute, so
	// git cannot read it as an option, and older git versions do not accept
	// --end-of-options after "bundle verify".
	if _, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Env:   bundleEnv(),
		Sub:   "bundle",
		Flags: []string{"verify", path},
	}); err != nil {
		return fmt.Errorf("verify bundle: %w", err)
	}
	return nil
}

// FetchBundle fetches refspecs from the bundle at bundlePath into repoDir.
//
// The objects are checked with fsck before any of them reach repoDir. git
// 2.48 and newer check the objects of a bundle fetch when fetch.fsckObjects is
// on, but older git versions down to the host floor do not. Thus the pack is
// first indexed with `index-pack --strict` into a temporary object directory
// (a quarantine) that reads the bases of the thin pack from repoDir. Only when
// that passes does the real fetch run, with transfer.fsckObjects and
// fetch.fsckObjects on, so a new git checks the objects a second time.
//
// A bundle that VerifyBundle refuses with the same opts is refused. Each git
// command that reads the bundle runs with GIT_ALLOC_LIMIT, so that a delta
// cannot make the host allocate an object of unlimited size. Tags are not
// fetched. The fetch writes FETCH_HEAD, because --no-write-fetch-head needs
// git 2.29 and the host floor is older. Nothing reads FETCH_HEAD in a host
// clone.
func FetchBundle(ctx context.Context, repoDir, bundlePath string, refspecs []string, opts ...BundleOption) error {
	if len(refspecs) == 0 {
		return errors.New("at least one refspec is required")
	}
	path, err := absBundlePath(bundlePath)
	if err != nil {
		return err
	}
	o := bundleOpts(opts)
	if err := VerifyBundle(ctx, repoDir, path, opts...); err != nil {
		return err
	}
	if err := fsckBundle(ctx, repoDir, path, o); err != nil {
		return err
	}

	if _, err := Run(ctx, Cmd{
		Dir: repoDir,
		Config: []string{
			"transfer.fsckObjects=true",
			"fetch.fsckObjects=true",
		},
		Env:      bundleEnv(),
		Sub:      "fetch",
		Flags:    []string{"--no-tags", "--no-recurse-submodules", "--quiet"},
		Operands: append([]string{path}, refspecs...),
	}); err != nil {
		return fmt.Errorf("fetch from bundle: %w", err)
	}
	return nil
}

// fsckBundle indexes the pack of a bundle with fsck on, in a quarantine object
// directory that is removed after. repoDir gets no object from it.
func fsckBundle(ctx context.Context, repoDir, path string, o bundleOptions) error {
	header, err := readBundleHeader(path, o)
	if err != nil {
		return err
	}

	objects, err := objectDir(ctx, repoDir)
	if err != nil {
		return err
	}
	// The quarantine is in the object directory of the repository because
	// git does the same for a push, and because a directory on the same
	// file system is the one place that is sure to be writable for git.
	quarantine, err := os.MkdirTemp(objects, "kvarn-incoming-")
	if err != nil {
		return fmt.Errorf("create quarantine: %w", err)
	}
	defer os.RemoveAll(quarantine)
	if err := os.Mkdir(filepath.Join(quarantine, "pack"), 0o755); err != nil {
		return fmt.Errorf("create quarantine: %w", err)
	}

	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open bundle: %w", err)
	}
	defer f.Close()
	if _, err := f.Seek(header.packOffset, io.SeekStart); err != nil {
		return fmt.Errorf("read bundle: %w", err)
	}

	if _, err := Run(ctx, Cmd{
		Dir: repoDir,
		Env: append(bundleEnv(),
			"GIT_OBJECT_DIRECTORY="+quarantine,
			"GIT_ALTERNATE_OBJECT_DIRECTORIES="+objects,
		),
		Sub: "index-pack",
		// One thread: GIT_ALLOC_LIMIT caps each allocation, so every extra
		// thread could hold one more object of up to that size at once.
		Flags: []string{"--stdin", "--fix-thin", "--strict", "--threads=1"},
		Input: f,
	}); err != nil {
		return fmt.Errorf("check bundle objects: %w", err)
	}
	return nil
}

// objectDir returns the absolute path of the object directory of repoDir.
func objectDir(ctx context.Context, repoDir string) (string, error) {
	out, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Sub:   "rev-parse",
		Flags: []string{"--git-path", "objects"},
	})
	if err != nil {
		return "", fmt.Errorf("find object directory: %w", err)
	}
	dir := strings.TrimSpace(out)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoDir, dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("find object directory: %w", err)
	}
	return abs, nil
}

func absBundlePath(p string) (string, error) {
	if p == "" {
		return "", errors.New("bundle path is required")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve bundle path: %w", err)
	}
	return abs, nil
}

// readBundleHeader reads and checks the text header of a bundle.
//
// A v2 header is the signature line, prerequisite lines ("-<oid> ...") and
// ref lines ("<oid> <ref>"), ended by an empty line. A v3 header adds
// capability lines ("@<key>=<value>") after the signature. Only the
// object-format capability is accepted: a filtered bundle ("@filter") does
// not hold all the objects of its commits, so the host could not use it.
// The limits of VerifyBundle apply here.
func readBundleHeader(path string, o bundleOptions) (bundleHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return bundleHeader{}, fmt.Errorf("open bundle: %w", err)
	}
	defer f.Close()

	r := bufio.NewReader(io.LimitReader(f, maxBundleHeader))
	var offset int64
	readLine := func() (string, error) {
		line, err := r.ReadString('\n')
		offset += int64(len(line))
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("bundle header is incomplete")
			}
			return "", fmt.Errorf("read bundle header: %w", err)
		}
		return strings.TrimSuffix(line, "\n"), nil
	}

	sig, err := readLine()
	if err != nil {
		return bundleHeader{}, err
	}
	v3 := false
	switch sig {
	case "# v2 git bundle":
	case "# v3 git bundle":
		v3 = true
	default:
		return bundleHeader{}, errors.New("file is not a v2 or v3 git bundle")
	}

	refs := map[string]bool{}
	prerequisites := 0
	for {
		line, err := readLine()
		if err != nil {
			return bundleHeader{}, err
		}
		switch {
		case line == "":
			if len(refs) == 0 {
				return bundleHeader{}, errors.New("bundle has no refs")
			}
			return bundleHeader{packOffset: offset}, nil
		case strings.HasPrefix(line, "@"):
			if !v3 {
				return bundleHeader{}, errors.New("bundle header has a capability line in a v2 bundle")
			}
			key, _, _ := strings.Cut(line[1:], "=")
			if key != "object-format" {
				return bundleHeader{}, fmt.Errorf("bundle capability %q is not supported", key)
			}
		case strings.HasPrefix(line, "-"):
			oid, _, _ := strings.Cut(line[1:], " ")
			if !isObjectID(oid) {
				return bundleHeader{}, fmt.Errorf("bundle prerequisite %q is not an object id", oid)
			}
			prerequisites++
			if prerequisites > maxBundlePrerequisites {
				return bundleHeader{}, fmt.Errorf("bundle has more than %d prerequisites", maxBundlePrerequisites)
			}
		default:
			oid, ref, ok := strings.Cut(line, " ")
			if !ok || !isObjectID(oid) || ref == "" {
				return bundleHeader{}, fmt.Errorf("bundle header line %q is not a ref", line)
			}
			if o.allowedRefs != nil && !o.allowedRefs[ref] {
				return bundleHeader{}, fmt.Errorf("bundle ref %q is not allowed", ref)
			}
			if refs[ref] {
				return bundleHeader{}, fmt.Errorf("bundle names the ref %q more than once", ref)
			}
			if len(refs) >= maxBundleRefs {
				return bundleHeader{}, fmt.Errorf("bundle has more than %d refs", maxBundleRefs)
			}
			refs[ref] = true
		}
	}
}

// CreateBundle writes a bundle to path that holds commit as ref and leaves
// out every commit that exclude reaches. The receiver must hold the excluded
// commits. An excluded commit that repoDir does not have is ignored, because
// such a commit cannot be in the bundle anyway.
//
// git bundle names only refs, so ref points at commit while the bundle is
// written, and is removed after. ref must not be in use in repoDir. When
// exclude reaches commit, the bundle would be empty, and git refuses it.
func CreateBundle(ctx context.Context, repoDir, path, ref, commit string, exclude []string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("bundle ref %q is not a full ref name", ref)
	}
	abs, err := absBundlePath(path)
	if err != nil {
		return err
	}
	oid, err := resolveCommit(ctx, repoDir, commit)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", commit, err)
	}
	// The values go in Flags, because git bundle create reads its revisions
	// like rev-list and older git versions do not take --end-of-options
	// there. Each one is an absolute path, a full ref name or an object id
	// that resolveCommit returned, so none can be read as an option.
	flags := []string{"create", abs, ref}
	var not []string
	for _, ex := range exclude {
		if ex == "" {
			continue
		}
		exOID, err := resolveCommit(ctx, repoDir, ex)
		if err != nil {
			continue
		}
		not = append(not, exOID)
	}
	if len(not) > 0 {
		flags = append(append(flags, "--not"), not...)
	}

	if _, err := Run(ctx, Cmd{Dir: repoDir, Sub: "update-ref", Operands: []string{ref, oid}}); err != nil {
		return fmt.Errorf("name the commit to bundle: %w", err)
	}
	defer func() {
		_, _ = Run(context.WithoutCancel(ctx), Cmd{Dir: repoDir, Sub: "update-ref", Flags: []string{"-d"}, Operands: []string{ref}})
	}()
	if _, err := Run(ctx, Cmd{Dir: repoDir, Sub: "bundle", Flags: flags}); err != nil {
		return fmt.Errorf("create bundle: %w", err)
	}
	return nil
}
