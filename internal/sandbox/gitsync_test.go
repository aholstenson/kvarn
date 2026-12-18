package sandbox_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/sandbox"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// growingRunner adds bytes to a file before it streams it out, the way an
// agent can write to a bundle between its size check and its transfer.
type growingRunner struct {
	*gitRunnerProxy
	extra int
}

func (g *growingRunner) StreamFromGuest(ctx context.Context, srcPath string, dest io.Writer) error {
	f, err := os.OpenFile(srcPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.Write(bytes.Repeat([]byte("x"), g.extra)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return g.gitRunnerProxy.StreamFromGuest(ctx, srcPath, dest)
}

// swappingRunner replaces the bundle that the export writes as the agent's
// user, after git wrote it and before the host takes it, the way an agent can
// try to make root read another file.
type swappingRunner struct {
	*gitRunnerProxy
	swap func(bundle string)
}

func (s *swappingRunner) Exec(ctx context.Context, req *v1.ExecRequest) (*v1.ExecResponse, error) {
	resp, err := s.gitRunnerProxy.Exec(ctx, req)
	if err == nil && !req.Privileged && len(req.Args) > 3 && strings.Contains(req.Args[1], "git bundle create") {
		s.swap(filepath.Join(req.Args[3], "export.bundle"))
	}
	return resp, err
}

// recordingRunner records where the runner writes a streamed file.
type recordingRunner struct {
	*gitRunnerProxy
	written []string
}

func (r *recordingRunner) StreamToGuest(ctx context.Context, destPath string, src io.Reader, size int64) error {
	r.written = append(r.written, destPath)
	return r.gitRunnerProxy.StreamToGuest(ctx, destPath, src, size)
}

// initRepo makes a repository in dir that never signs and has an identity,
// whatever the global git config of the host says.
func initRepo(dir string) {
	GinkgoHelper()
	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	git(dir, "init", "-q", "-b", "main")
	configRepo(dir)
}

func configRepo(dir string) {
	GinkgoHelper()
	git(dir, "config", "user.email", "test@example.com")
	git(dir, "config", "user.name", "Test")
	git(dir, "config", "commit.gpgsign", "false")
	git(dir, "config", "tag.gpgsign", "false")
}

// bundlePrerequisites returns the commits a bundle file needs the receiver to
// have, from the header of the file.
func bundlePrerequisites(path string) []string {
	GinkgoHelper()
	f, err := os.Open(path)
	Expect(err).NotTo(HaveOccurred())
	defer f.Close()
	var prereqs []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		if strings.HasPrefix(line, "-") {
			prereqs = append(prereqs, strings.Fields(line[1:])[0])
		}
	}
	return prereqs
}

var _ = Describe("Guest git sync", func() {
	var (
		ctx      context.Context
		runner   *gitRunnerProxy
		root     string
		tmp      string
		transfer string
		ws       string
		base     string
	)

	BeforeEach(func() {
		ctx = context.Background()
		runner = newGitRunner()
		root = GinkgoT().TempDir()

		// The guest's temporary files go to TMPDIR; a private one shows
		// whether they are removed.
		tmp = filepath.Join(root, "tmp")
		Expect(os.MkdirAll(tmp, 0o755)).To(Succeed())
		old, had := os.LookupEnv("TMPDIR")
		Expect(os.Setenv("TMPDIR", tmp)).To(Succeed())
		DeferCleanup(func() {
			if had {
				os.Setenv("TMPDIR", old)
			} else {
				os.Unsetenv("TMPDIR")
			}
		})

		// The transfers run without root here, as the user of the test.
		transfer = filepath.Join(root, "transfer")
		me, err := user.Current()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(sandbox.SetGitTransferForTest(transfer, me.Username))

		ws = filepath.Join(root, "workspace")
		initRepo(ws)
		writeFile(ws, ".gitignore", "*.log\n", 0o644)
		writeFile(ws, "plain.txt", "original\n", 0o644)
		writeFile(ws, "stale.txt", "remove me\n", 0o644)
		writeFile(ws, "docs/guide.md", "guide\n", 0o644)
		git(ws, "add", "-A")
		git(ws, "commit", "-q", "-m", "baseline")
		base = gitOut(ws, "rev-parse", "HEAD")
	})

	// makeChanges leaves the workspace as an agent does in a turn: some
	// changes staged, most not, and one ignored file.
	makeChanges := func(dir string) {
		GinkgoHelper()
		writeFile(dir, "plain.txt", "updated\n", 0o644)
		writeFile(dir, "new.sh", "#!/bin/sh\n", 0o755)
		writeFile(dir, "nested/dir/file.txt", "nested\n", 0o644)
		Expect(os.Remove(filepath.Join(dir, "stale.txt"))).To(Succeed())
		writeFile(dir, "build.log", "ignored\n", 0o644)
		writeFile(dir, "staged.txt", "staged\n", 0o644)
		git(dir, "add", "staged.txt")
	}

	// tempLeft lists what the guest left in its temp directory and in the
	// transfer directory.
	tempLeft := func() []string {
		GinkgoHelper()
		var names []string
		for _, d := range []string{tmp, transfer} {
			entries, err := os.ReadDir(d)
			if os.IsNotExist(err) {
				continue
			}
			Expect(err).NotTo(HaveOccurred())
			for _, e := range entries {
				names = append(names, filepath.Join(d, e.Name()))
			}
		}
		return names
	}

	exportRefs := func(dir string) string {
		GinkgoHelper()
		return gitOut(dir, "for-each-ref", "refs/kvarn/")
	}

	Describe("CaptureWorkspace", func() {
		It("gives only the head for a clean worktree", func() {
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap).To(Equal(sandbox.WorkspaceSnapshot{Head: base}))
		})

		It("records every change as a WIP commit on top of the head", func() {
			makeChanges(ws)
			index, err := os.ReadFile(filepath.Join(ws, ".git", "index"))
			Expect(err).NotTo(HaveOccurred())
			status := gitOut(ws, "status", "--porcelain")
			reflog := gitOut(ws, "reflog")
			refs := gitOut(ws, "for-each-ref")

			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap.Head).To(Equal(base))
			Expect(snap.WIP).To(MatchRegexp(`^[0-9a-f]{40}$`))
			Expect(gitOut(ws, "rev-parse", snap.WIP+"^")).To(Equal(base))

			files := strings.Split(gitOut(ws, "ls-tree", "-r", "--name-only", snap.WIP), "\n")
			Expect(files).To(ConsistOf(".gitignore", "plain.txt", "docs/guide.md", "new.sh", "nested/dir/file.txt", "staged.txt"))
			Expect(gitOut(ws, "show", snap.WIP+":plain.txt")).To(Equal("updated"))
			Expect(gitOut(ws, "ls-tree", snap.WIP, "new.sh")).To(HavePrefix("100755"))

			By("leaving the agent's index, HEAD, refs and reflog as they were")
			after, err := os.ReadFile(filepath.Join(ws, ".git", "index"))
			Expect(err).NotTo(HaveOccurred())
			Expect(after).To(Equal(index))
			Expect(gitOut(ws, "status", "--porcelain")).To(Equal(status))
			Expect(gitOut(ws, "diff", "--cached", "--name-only")).To(Equal("staged.txt"))
			Expect(gitOut(ws, "symbolic-ref", "HEAD")).To(Equal("refs/heads/main"))
			Expect(gitOut(ws, "reflog")).To(Equal(reflog))
			Expect(gitOut(ws, "for-each-ref")).To(Equal(refs))
			Expect(tempLeft()).To(BeEmpty())
		})

		It("records files that the index marks as unchanged or skipped", func() {
			writeFile(ws, "assumed file.txt", "assumed\n", 0o644)
			writeFile(ws, "gone.txt", "gone\n", 0o644)
			writeFile(ws, "skipped.txt", "skipped\n", 0o644)
			writeFile(ws, "away/kept.txt", "kept\n", 0o644)
			git(ws, "add", "-A")
			git(ws, "commit", "-q", "-m", "flagged")
			head := gitOut(ws, "rev-parse", "HEAD")
			git(ws, "update-index", "--assume-unchanged", "assumed file.txt", "gone.txt")
			git(ws, "update-index", "--skip-worktree", "skipped.txt", "away/kept.txt")

			writeFile(ws, "assumed file.txt", "changed\n", 0o644)
			Expect(os.Remove(filepath.Join(ws, "gone.txt"))).To(Succeed())
			writeFile(ws, "skipped.txt", "changed\n", 0o644)
			Expect(os.RemoveAll(filepath.Join(ws, "away"))).To(Succeed())
			Expect(gitOut(ws, "status", "--porcelain")).To(BeEmpty(), "git status hides the changes")
			index, err := os.ReadFile(filepath.Join(ws, ".git", "index"))
			Expect(err).NotTo(HaveOccurred())

			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap.Head).To(Equal(head))
			Expect(snap.WIP).NotTo(BeEmpty())
			Expect(gitOut(ws, "show", snap.WIP+":assumed file.txt")).To(Equal("changed"))
			Expect(gitOut(ws, "show", snap.WIP+":skipped.txt")).To(Equal("changed"))
			files := strings.Split(gitOut(ws, "ls-tree", "-r", "--name-only", snap.WIP), "\n")
			Expect(files).NotTo(ContainElement("gone.txt"), "a deleted assume-unchanged file is deleted")
			Expect(files).To(ContainElement("away/kept.txt"), "a skipped file that is not in the worktree stays")

			By("leaving the bits in the agent's index")
			after, err := os.ReadFile(filepath.Join(ws, ".git", "index"))
			Expect(err).NotTo(HaveOccurred())
			Expect(after).To(Equal(index))
			flags := strings.Split(gitOut(ws, "ls-files", "-v"), "\n")
			Expect(flags).To(ContainElements("h assumed file.txt", "h gone.txt", "S skipped.txt", "S away/kept.txt"))
			Expect(tempLeft()).To(BeEmpty())
		})

		It("records a file that changed in the same second as the index", func() {
			// Only the size and the whole-second time tell git that a file
			// changed, so the change below has the same stat data as the
			// index entry. Git finds it only because the entry is as new as
			// the index file, which the copy of the index must keep.
			git(ws, "config", "core.checkStat", "minimal")
			git(ws, "config", "core.trustctime", "false")
			writeFile(ws, "racy.txt", "aaaa\n", 0o644)
			git(ws, "add", "racy.txt")
			git(ws, "commit", "-q", "-m", "racy")
			stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
			racy := filepath.Join(ws, "racy.txt")
			Expect(os.Chtimes(racy, stamp, stamp)).To(Succeed())
			git(ws, "update-index", "--really-refresh")

			writeFile(ws, "racy.txt", "bbbb\n", 0o644)
			Expect(os.Chtimes(racy, stamp, stamp)).To(Succeed())
			Expect(os.Chtimes(filepath.Join(ws, ".git", "index"), stamp, stamp)).To(Succeed())

			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap.WIP).NotTo(BeEmpty())
			Expect(gitOut(ws, "show", snap.WIP+":racy.txt")).To(Equal("bbbb"))
			Expect(gitOut(ws, "status", "--porcelain")).To(Equal("M racy.txt"), "git itself sees the change")
		})

		It("records files outside the patterns of a sparse checkout", func() {
			writeFile(ws, "away/kept.txt", "kept\n", 0o644)
			writeFile(ws, "away/edited.txt", "edited\n", 0o644)
			git(ws, "add", "-A")
			git(ws, "commit", "-q", "-m", "away")
			git(ws, "sparse-checkout", "set", "--cone", "--sparse-index", "docs")
			Expect(filepath.Join(ws, "away")).NotTo(BeADirectory())

			writeFile(ws, "away/edited.txt", "changed\n", 0o644)
			writeFile(ws, "away/new.txt", "new\n", 0o644)
			writeFile(ws, "docs/guide.md", "changed\n", 0o644)

			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap.WIP).NotTo(BeEmpty())
			Expect(gitOut(ws, "show", snap.WIP+":away/edited.txt")).To(Equal("changed"))
			Expect(gitOut(ws, "show", snap.WIP+":away/new.txt")).To(Equal("new"))
			Expect(gitOut(ws, "show", snap.WIP+":away/kept.txt")).To(Equal("kept"))
			Expect(gitOut(ws, "show", snap.WIP+":docs/guide.md")).To(Equal("changed"))
			Expect(gitOut(ws, "show", snap.WIP+":plain.txt")).To(Equal("original"))
		})

		It("gives the commit of a detached HEAD", func() {
			writeFile(ws, "plain.txt", "second\n", 0o644)
			git(ws, "commit", "-q", "-am", "second")
			git(ws, "checkout", "-q", "--detach", base)

			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap).To(Equal(sandbox.WorkspaceSnapshot{Head: base}))
		})

		It("gives a root WIP commit in a repository without commits", func() {
			empty := filepath.Join(root, "empty")
			initRepo(empty)

			snap, err := sandbox.CaptureWorkspace(ctx, runner, empty)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap).To(Equal(sandbox.WorkspaceSnapshot{}), "nothing to record")

			writeFile(empty, "first.txt", "first\n", 0o644)
			snap, err = sandbox.CaptureWorkspace(ctx, runner, empty)
			Expect(err).NotTo(HaveOccurred())
			Expect(snap.Head).To(BeEmpty())
			Expect(snap.WIP).NotTo(BeEmpty())
			Expect(gitOut(empty, "rev-list", "--parents", "-n", "1", snap.WIP)).To(Equal(snap.WIP), "no parent")
			Expect(gitOut(empty, "show", snap.WIP+":first.txt")).To(Equal("first"))
		})

		Describe("an operation in progress", func() {
			// gitMay runs a git command that can stop for a conflict.
			gitMay := func(dir string, args ...string) {
				GinkgoHelper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				_, _ = cmd.CombinedOutput()
			}

			// branchFrom makes a branch from base with one commit that writes
			// content to path, and returns that commit.
			branchFrom := func(name, path, content string) string {
				GinkgoHelper()
				git(ws, "checkout", "-q", "-b", name, base)
				writeFile(ws, path, content, 0o644)
				git(ws, "add", path)
				git(ws, "commit", "-q", "-m", name)
				sha := gitOut(ws, "rev-parse", "HEAD")
				git(ws, "checkout", "-q", "main")
				return sha
			}

			// gitState is what a capture must not change.
			gitState := func() string {
				GinkgoHelper()
				return gitOut(ws, "status", "--porcelain=v2", "--branch") + "\n" + gitOut(ws, "rev-parse", "HEAD")
			}

			It("is not reported for a clean worktree", func() {
				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Operation).To(Equal(sandbox.OperationNone))
				Expect(snap.OperationCommits).To(BeEmpty())
			})

			It("reports a resolved merge that is not committed, with the merge result as WIP", func() {
				other := branchFrom("feature", "plain.txt", "theirs\n")
				writeFile(ws, "plain.txt", "ours\n", 0o644)
				git(ws, "commit", "-q", "-am", "ours")
				head := gitOut(ws, "rev-parse", "HEAD")
				gitMay(ws, "merge", "feature")
				writeFile(ws, "plain.txt", "resolved\n", 0o644)
				git(ws, "add", "plain.txt")
				before := gitState()

				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Head).To(Equal(head))
				Expect(snap.Operation).To(Equal(sandbox.OperationMerge))
				Expect(snap.OperationCommits).To(Equal([]string{other}))
				Expect(snap.WIP).NotTo(BeEmpty())
				Expect(gitOut(ws, "show", snap.WIP+":plain.txt")).To(Equal("resolved"))
				Expect(gitState()).To(Equal(before), "the capture does not change the merge")
				Expect(gitOut(ws, "rev-parse", "MERGE_HEAD")).To(Equal(other))
			})

			It("reports a clean merge started with --no-commit", func() {
				other := branchFrom("feature", "other.txt", "other\n")
				git(ws, "merge", "--no-commit", "--no-ff", "feature")

				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Operation).To(Equal(sandbox.OperationMerge))
				Expect(snap.OperationCommits).To(Equal([]string{other}))
				Expect(gitOut(ws, "show", snap.WIP+":other.txt")).To(Equal("other"))
			})

			It("reports every commit of an octopus merge", func() {
				one := branchFrom("one", "one.txt", "one\n")
				two := branchFrom("two", "two.txt", "two\n")
				git(ws, "merge", "--no-commit", "one", "two")

				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Operation).To(Equal(sandbox.OperationMerge))
				Expect(snap.OperationCommits).To(Equal([]string{one, two}))
			})

			It("reports a cherry-pick that stopped", func() {
				other := branchFrom("feature", "plain.txt", "theirs\n")
				writeFile(ws, "plain.txt", "ours\n", 0o644)
				git(ws, "commit", "-q", "-am", "ours")
				gitMay(ws, "cherry-pick", other)
				before := gitState()

				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Operation).To(Equal(sandbox.OperationCherryPick))
				Expect(snap.OperationCommits).To(Equal([]string{other}))
				Expect(gitState()).To(Equal(before))
			})

			It("reports a revert that stopped", func() {
				writeFile(ws, "plain.txt", "second\n", 0o644)
				git(ws, "commit", "-q", "-am", "second")
				second := gitOut(ws, "rev-parse", "HEAD")
				writeFile(ws, "plain.txt", "third\n", 0o644)
				git(ws, "commit", "-q", "-am", "third")
				gitMay(ws, "revert", "--no-edit", second)

				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Operation).To(Equal(sandbox.OperationRevert))
				Expect(snap.OperationCommits).To(Equal([]string{second}))
			})

			It("reports a rebase that stopped", func() {
				branchFrom("feature", "plain.txt", "theirs\n")
				writeFile(ws, "plain.txt", "ours\n", 0o644)
				git(ws, "commit", "-q", "-am", "ours")
				gitMay(ws, "rebase", "feature")
				before := gitState()

				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Operation).To(Equal(sandbox.OperationRebase))
				Expect(snap.OperationCommits).To(BeEmpty())
				Expect(gitState()).To(Equal(before))
			})

			It("reports a rebase of the apply backend that stopped", func() {
				branchFrom("feature", "plain.txt", "theirs\n")
				writeFile(ws, "plain.txt", "ours\n", 0o644)
				git(ws, "commit", "-q", "-am", "ours")
				gitMay(ws, "rebase", "--apply", "feature")

				snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				Expect(snap.Operation).To(Equal(sandbox.OperationRebase))
			})
		})
	})

	Describe("ExportCommits", func() {
		var host string

		BeforeEach(func() {
			host = filepath.Join(root, "host")
			git(root, "clone", "-q", ws, host)
			configRepo(host)
		})

		// fetchBundle fetches the export refs of a bundle into the host.
		fetchBundle := func(data []byte) {
			GinkgoHelper()
			path := filepath.Join(root, "in.bundle")
			Expect(os.WriteFile(path, data, 0o600)).To(Succeed())
			git(host, "fetch", "-q", path, "refs/kvarn/export/*:refs/kvarn/import/*")
		}

		It("carries new commits and the WIP commit to the host", func() {
			writeFile(ws, "plain.txt", "first change\n", 0o644)
			git(ws, "commit", "-q", "-am", "one")
			writeFile(ws, "second.txt", "second\n", 0o644)
			git(ws, "add", "second.txt")
			git(ws, "commit", "-q", "-m", "two")
			makeChanges(ws)
			head := gitOut(ws, "rev-parse", "HEAD")

			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())

			var buf bytes.Buffer
			empty, err := sandbox.ExportCommits(ctx, runner, ws, snap, []string{base}, 0, &buf)
			Expect(err).NotTo(HaveOccurred())
			Expect(empty).To(BeFalse())

			fetchBundle(buf.Bytes())
			Expect(gitOut(host, "rev-parse", "refs/kvarn/import/head")).To(Equal(head))
			Expect(gitOut(host, "rev-parse", "refs/kvarn/import/wip")).To(Equal(snap.WIP))
			Expect(gitOut(host, "rev-list", "--count", base+"..refs/kvarn/import/head")).To(Equal("2"))
			Expect(gitOut(host, "show", "refs/kvarn/import/wip:nested/dir/file.txt")).To(Equal("nested"))

			By("removing the export refs and the bundle in the guest")
			Expect(exportRefs(ws)).To(BeEmpty())
			Expect(tempLeft()).To(BeEmpty())
			Expect(gitOut(ws, "symbolic-ref", "HEAD")).To(Equal("refs/heads/main"))
			Expect(gitOut(ws, "rev-parse", "HEAD")).To(Equal(head))
		})

		It("leaves out what origin's remote-tracking refs hold", func() {
			writeFile(ws, "plain.txt", "first change\n", 0o644)
			git(ws, "commit", "-q", "-am", "one")
			fetched := gitOut(ws, "rev-parse", "HEAD")
			git(ws, "update-ref", "refs/remotes/origin/feature", fetched)
			writeFile(ws, "plain.txt", "second change\n", 0o644)
			git(ws, "commit", "-q", "-am", "two")

			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			var buf bytes.Buffer
			_, err = sandbox.ExportCommits(ctx, runner, ws, snap, nil, 0, &buf)
			Expect(err).NotTo(HaveOccurred())

			path := filepath.Join(root, "out.bundle")
			Expect(os.WriteFile(path, buf.Bytes(), 0o600)).To(Succeed())
			Expect(bundlePrerequisites(path)).To(ConsistOf(fetched))
		})

		It("reports empty when the host has everything", func() {
			var buf bytes.Buffer
			empty, err := sandbox.ExportCommits(ctx, runner, ws, sandbox.WorkspaceSnapshot{Head: base}, []string{base}, 0, &buf)
			Expect(err).NotTo(HaveOccurred())
			Expect(empty).To(BeTrue())
			Expect(buf.Len()).To(BeZero())
			Expect(exportRefs(ws)).To(BeEmpty())
			Expect(tempLeft()).To(BeEmpty())
		})

		It("sends only the WIP ref when the host has the head", func() {
			makeChanges(ws)
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())

			var buf bytes.Buffer
			empty, err := sandbox.ExportCommits(ctx, runner, ws, snap, []string{base}, 0, &buf)
			Expect(err).NotTo(HaveOccurred())
			Expect(empty).To(BeFalse())

			fetchBundle(buf.Bytes())
			Expect(gitOut(host, "for-each-ref", "--format=%(refname)", "refs/kvarn/import/")).To(Equal("refs/kvarn/import/wip"))
			Expect(gitOut(host, "rev-parse", "refs/kvarn/import/wip")).To(Equal(snap.WIP))
		})

		It("ignores an excluded commit that the guest does not have", func() {
			writeFile(ws, "plain.txt", "first change\n", 0o644)
			git(ws, "commit", "-q", "-am", "one")
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())

			missing := strings.Repeat("ab", 20)
			var buf bytes.Buffer
			empty, err := sandbox.ExportCommits(ctx, runner, ws, snap, []string{missing, base}, 0, &buf)
			Expect(err).NotTo(HaveOccurred())
			Expect(empty).To(BeFalse())

			fetchBundle(buf.Bytes())
			Expect(gitOut(host, "rev-parse", "refs/kvarn/import/head")).To(Equal(snap.Head))
		})

		It("refuses a bundle larger than the limit", func() {
			writeFile(ws, "plain.txt", strings.Repeat("large content\n", 1000), 0o644)
			git(ws, "commit", "-q", "-am", "one")
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())

			var buf bytes.Buffer
			_, err = sandbox.ExportCommits(ctx, runner, ws, snap, []string{base}, 10, &buf)
			Expect(err).To(MatchError(sandbox.ErrBundleTooLarge))
			Expect(buf.Len()).To(BeZero())
			Expect(exportRefs(ws)).To(BeEmpty())
			Expect(tempLeft()).To(BeEmpty())
		})

		Describe("a bundle that the agent replaces", func() {
			var (
				snap   sandbox.WorkspaceSnapshot
				secret string
			)

			BeforeEach(func() {
				writeFile(ws, "plain.txt", "first change\n", 0o644)
				git(ws, "commit", "-q", "-am", "one")
				var err error
				snap, err = sandbox.CaptureWorkspace(ctx, runner, ws)
				Expect(err).NotTo(HaveOccurred())
				secret = filepath.Join(root, "secret")
				Expect(os.WriteFile(secret, []byte("root only\n"), 0o600)).To(Succeed())
			})

			refused := func(swap func(bundle string)) {
				GinkgoHelper()
				swapper := &swappingRunner{gitRunnerProxy: runner, swap: swap}
				var buf bytes.Buffer
				_, err := sandbox.ExportCommits(ctx, swapper, ws, snap, []string{base}, 0, &buf)
				Expect(err).To(MatchError(ContainSubstring("not a regular file")))
				Expect(buf.Len()).To(BeZero(), "nothing is read")
				Expect(tempLeft()).To(BeEmpty())
				Expect(os.ReadFile(secret)).To(Equal([]byte("root only\n")))
			}

			It("refuses a symlink", func() {
				refused(func(bundle string) {
					Expect(os.Remove(bundle)).To(Succeed())
					Expect(os.Symlink(secret, bundle)).To(Succeed())
				})
			})

			It("refuses a hard link", func() {
				refused(func(bundle string) {
					Expect(os.Remove(bundle)).To(Succeed())
					Expect(os.Link(secret, bundle)).To(Succeed())
				})
			})

			It("refuses a directory", func() {
				refused(func(bundle string) {
					Expect(os.Remove(bundle)).To(Succeed())
					Expect(os.Mkdir(bundle, 0o700)).To(Succeed())
				})
			})
		})

		It("stops a bundle that grows past the limit during the transfer", func() {
			writeFile(ws, "plain.txt", "first change\n", 0o644)
			git(ws, "commit", "-q", "-am", "one")
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())

			grower := &growingRunner{gitRunnerProxy: runner, extra: 1 << 20}
			var buf bytes.Buffer
			_, err = sandbox.ExportCommits(ctx, grower, ws, snap, []string{base}, 64<<10, &buf)
			Expect(err).To(MatchError(sandbox.ErrBundleTooLarge))
			Expect(buf.Len()).To(BeNumerically("<=", 64<<10))
			Expect(tempLeft()).To(BeEmpty())
		})
	})

	Describe("RestoreWIP", func() {
		It("puts the uncommitted changes into a fresh checkout of the head", func() {
			makeChanges(ws)
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			git(ws, "update-ref", "refs/tags/wip", snap.WIP)

			fresh := filepath.Join(root, "fresh")
			git(root, "clone", "-q", ws, fresh)
			configRepo(fresh)
			Expect(gitOut(fresh, "rev-parse", "HEAD")).To(Equal(base))
			stage := gitOut(fresh, "ls-files", "--stage")

			Expect(sandbox.RestoreWIP(ctx, runner, fresh, snap.WIP)).To(Succeed())

			Expect(os.ReadFile(filepath.Join(fresh, "plain.txt"))).To(Equal([]byte("updated\n")))
			Expect(os.ReadFile(filepath.Join(fresh, "nested/dir/file.txt"))).To(Equal([]byte("nested\n")))
			Expect(os.ReadFile(filepath.Join(fresh, "staged.txt"))).To(Equal([]byte("staged\n")))
			Expect(modeOf(filepath.Join(fresh, "new.sh"))).To(Equal(os.FileMode(0o755)))
			Expect(filepath.Join(fresh, "stale.txt")).NotTo(BeAnExistingFile())

			By("leaving HEAD and the index at the head")
			Expect(gitOut(fresh, "rev-parse", "HEAD")).To(Equal(base))
			Expect(gitOut(fresh, "ls-files", "--stage")).To(Equal(stage))

			By("giving the same tree when it is captured again")
			again, err := sandbox.CaptureWorkspace(ctx, runner, fresh)
			Expect(err).NotTo(HaveOccurred())
			Expect(gitOut(fresh, "rev-parse", again.WIP+"^{tree}")).To(Equal(gitOut(ws, "rev-parse", snap.WIP+"^{tree}")))
		})

		It("refuses a commit the guest does not have", func() {
			Expect(sandbox.RestoreWIP(ctx, runner, ws, strings.Repeat("ab", 20))).To(MatchError(ContainSubstring("no commit")))
		})
	})

	Describe("ConfigureRemote", func() {
		It("adds origin when there is none", func() {
			Expect(sandbox.ConfigureRemote(ctx, runner, ws, "http://10.0.2.1:4418/repo.git")).To(Succeed())
			Expect(gitOut(ws, "config", "remote.origin.url")).To(Equal("http://10.0.2.1:4418/repo.git"))
			Expect(gitOut(ws, "config", "--get-all", "remote.origin.fetch")).To(Equal("+refs/heads/*:refs/remotes/origin/*"))
		})

		It("replaces the URL, the refspecs and the push URL of origin", func() {
			git(ws, "remote", "add", "origin", "https://forge.example.com/repo.git")
			git(ws, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
			git(ws, "config", "--add", "remote.origin.fetch", "+refs/heads/dev:refs/remotes/origin/dev")
			git(ws, "config", "remote.origin.pushurl", "https://forge.example.com/push.git")
			git(ws, "update-ref", "refs/remotes/origin/main", base)

			Expect(sandbox.ConfigureRemote(ctx, runner, ws, sandbox.GitRemoteURL())).To(Succeed())
			Expect(gitOut(ws, "config", "remote.origin.url")).To(Equal(sandbox.GitRemoteURL()))
			Expect(gitOut(ws, "config", "--get-all", "remote.origin.fetch")).To(Equal("+refs/heads/*:refs/remotes/origin/*"))
			Expect(gitOut(ws, "config", "--get-regexp", `^remote\.origin\.`)).NotTo(ContainSubstring("pushurl"))
			Expect(gitOut(ws, "rev-parse", "refs/remotes/origin/main")).To(Equal(base), "the fetched refs stay")
		})

		It("refuses an empty URL", func() {
			Expect(sandbox.ConfigureRemote(ctx, runner, ws, "")).To(HaveOccurred())
		})
	})

	Describe("ImportCommits", func() {
		It("fetches a bundle that the host made into the guest", func() {
			host := filepath.Join(root, "host")
			git(root, "clone", "-q", ws, host)
			configRepo(host)
			writeFile(host, "plain.txt", "from the forge\n", 0o644)
			git(host, "commit", "-q", "-am", "upstream")
			upstream := gitOut(host, "rev-parse", "HEAD")
			path := filepath.Join(root, "host.bundle")
			git(host, "bundle", "create", "-q", path, "main", "^"+base)

			data, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			recorder := &recordingRunner{gitRunnerProxy: runner}
			Expect(sandbox.ImportCommits(ctx, recorder, ws, bytes.NewReader(data), int64(len(data)),
				[]string{"+refs/heads/main:refs/remotes/origin/main"})).To(Succeed())

			By("writing the bundle only into a transfer directory")
			Expect(recorder.written).To(HaveLen(1))
			Expect(recorder.written[0]).To(MatchRegexp(`^` + transfer + `/import\.[A-Za-z0-9]+/import\.bundle$`))

			Expect(gitOut(ws, "rev-parse", "refs/remotes/origin/main")).To(Equal(upstream))
			Expect(gitOut(ws, "rev-parse", "HEAD")).To(Equal(base), "the agent's branch does not move")
			Expect(filepath.Join(ws, ".git", "FETCH_HEAD")).NotTo(BeAnExistingFile())
			Expect(tempLeft()).To(BeEmpty())
		})

		It("refuses an import without refspecs", func() {
			Expect(sandbox.ImportCommits(ctx, runner, ws, bytes.NewReader(nil), 0, nil)).To(HaveOccurred())
		})
	})

	Describe("AdoptCommit", func() {
		It("moves the branch to a commit of the worktree and leaves the files alone", func() {
			makeChanges(ws)
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())

			Expect(sandbox.AdoptCommit(ctx, runner, ws, snap.WIP)).To(Succeed())

			Expect(gitOut(ws, "symbolic-ref", "HEAD")).To(Equal("refs/heads/main"))
			Expect(gitOut(ws, "rev-parse", "main")).To(Equal(snap.WIP))
			Expect(gitOut(ws, "status", "--porcelain")).To(BeEmpty())
			Expect(os.ReadFile(filepath.Join(ws, "plain.txt"))).To(Equal([]byte("updated\n")))
			Expect(filepath.Join(ws, "build.log")).To(BeAnExistingFile(), "the ignored file stays")
			Expect(filepath.Join(ws, "stale.txt")).NotTo(BeAnExistingFile())
		})

		It("moves a detached HEAD", func() {
			git(ws, "checkout", "-q", "--detach")
			makeChanges(ws)
			snap, err := sandbox.CaptureWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())

			Expect(sandbox.AdoptCommit(ctx, runner, ws, snap.WIP)).To(Succeed())
			Expect(gitOut(ws, "rev-parse", "HEAD")).To(Equal(snap.WIP))
			Expect(gitOut(ws, "rev-parse", "main")).To(Equal(base))
			Expect(gitOut(ws, "status", "--porcelain")).To(BeEmpty())
		})
	})
})
