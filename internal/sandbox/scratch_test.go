package sandbox_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/sandbox"
)

var _ = Describe("Scratch reads", func() {
	var (
		ctx     context.Context
		runner  *gitRunnerProxy
		scratch string
		outside string
	)

	BeforeEach(func() {
		ctx = context.Background()
		runner = newGitRunner()
		dir := GinkgoT().TempDir()
		scratch = filepath.Join(dir, "scratch")
		outside = filepath.Join(dir, "secret.txt")
		Expect(os.MkdirAll(filepath.Join(scratch, "out"), 0o755)).To(Succeed())
		Expect(os.WriteFile(outside, []byte("secret\n"), 0o644)).To(Succeed())
	})

	read := func(rel string, limit int) sandbox.ScratchFile {
		GinkgoHelper()
		f, err := sandbox.ReadScratchFile(ctx, runner, scratch, rel, limit)
		Expect(err).NotTo(HaveOccurred())
		return f
	}

	It("reads a file with bytes that are not UTF-8", func() {
		png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0xff, 0x00, 0xfe}
		writeFile(scratch, "out/chart.png", string(png), 0o644)

		f := read("out/chart.png", 1024)
		Expect(f.Exists).To(BeTrue())
		Expect(f.Executable).To(BeFalse())
		Expect(f.Content).To(Equal(png))
		Expect(f.Size).To(Equal(int64(len(png))))
		Expect(f.Truncated).To(BeFalse())
	})

	It("cuts the content at the limit and keeps the full size", func() {
		writeFile(scratch, "big.log", strings.Repeat("x", 3000), 0o644)
		f := read("big.log", 100)
		Expect(f.Content).To(HaveLen(100))
		Expect(f.Size).To(Equal(int64(3000)))
		Expect(f.Truncated).To(BeTrue())
	})

	It("reports an executable file", func() {
		writeFile(scratch, "run.sh", "#!/bin/sh\n", 0o755)
		Expect(read("run.sh", 100).Executable).To(BeTrue())
	})

	It("reports no file for a missing path, a directory and the scratch directory itself", func() {
		Expect(read("nope.txt", 100).Exists).To(BeFalse())
		Expect(read("nope/deeper.txt", 100).Exists).To(BeFalse())
		Expect(read("out", 100).Exists).To(BeFalse())
		Expect(os.Symlink(".", filepath.Join(scratch, "self"))).To(Succeed())
		Expect(read("self", 100).Exists).To(BeFalse())
	})

	It("reports no file when the scratch directory is gone", func() {
		Expect(os.RemoveAll(scratch)).To(Succeed())
		Expect(read("out/chart.png", 100).Exists).To(BeFalse())
	})

	It("follows a symlink that stays inside the scratch directory", func() {
		writeFile(scratch, "out/real.txt", "real\n", 0o644)
		Expect(os.Symlink("out/real.txt", filepath.Join(scratch, "latest"))).To(Succeed())
		Expect(string(read("latest", 100).Content)).To(Equal("real\n"))
	})

	It("refuses a symlink that leads out of the scratch directory", func() {
		Expect(os.Symlink(outside, filepath.Join(scratch, "leak"))).To(Succeed())
		Expect(os.Symlink(filepath.Dir(outside), filepath.Join(scratch, "up"))).To(Succeed())
		for _, rel := range []string{"leak", "up/secret.txt"} {
			_, err := sandbox.ReadScratchFile(ctx, runner, scratch, rel, 100)
			Expect(err).To(MatchError(sandbox.ErrOutsideScratch), rel)
		}
	})

	It("refuses a path that is not relative and clean", func() {
		for _, rel := range []string{"", "/etc/passwd", "../secret.txt", "out/../../secret.txt", "./a", "a//b"} {
			_, err := sandbox.ReadScratchFile(ctx, runner, scratch, rel, 100)
			Expect(err).To(MatchError(sandbox.ErrInvalidScratchPath), "path %q", rel)
		}
	})

	Describe("ScratchRelPath", func() {
		It("accepts a relative path and the absolute path in the guest", func() {
			for in, want := range map[string]string{
				"out/chart.png":                       "out/chart.png",
				sandbox.ScratchDir + "/out/chart.png": "out/chart.png",
			} {
				got, err := sandbox.ScratchRelPath(in)
				Expect(err).NotTo(HaveOccurred(), in)
				Expect(got).To(Equal(want), in)
			}
		})

		It("refuses any other path", func() {
			for _, in := range []string{
				"", "/etc/passwd", sandbox.ScratchDir, sandbox.ScratchDir + "/",
				sandbox.ScratchDir + "/../workspace/x", sandbox.ScratchDir + "x/a",
				sandbox.AttachmentsDir + "/spec.md", "../x", "a/./b",
			} {
				_, err := sandbox.ScratchRelPath(in)
				Expect(err).To(MatchError(sandbox.ErrInvalidScratchPath), "path %q", in)
			}
		})
	})
})
