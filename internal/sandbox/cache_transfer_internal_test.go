package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OwnedDirs", func() {
	It("returns the full chain below the kvarn home for a nested path", func() {
		Expect(OwnedDirs("/home/kvarn/.cache/nix")).To(Equal([]string{
			"/home/kvarn/.cache",
			"/home/kvarn/.cache/nix",
		}))
	})

	It("returns the deeper chain for multi-level paths", func() {
		Expect(OwnedDirs("/home/kvarn/.bun/install/cache")).To(Equal([]string{
			"/home/kvarn/.bun",
			"/home/kvarn/.bun/install",
			"/home/kvarn/.bun/install/cache",
		}))
	})

	It("returns just the leaf for a direct child of the home dir", func() {
		Expect(OwnedDirs("/home/kvarn/go")).To(Equal([]string{"/home/kvarn/go"}))
	})

	It("returns just the leaf for paths outside the home dir", func() {
		Expect(OwnedDirs("/opt/cache")).To(Equal([]string{"/opt/cache"}))
	})
})

// fakeTools puts a chown and a tar on PATH that only write their arguments to
// a log, so the cache scripts can run as the user of the test, who can not
// give a file to the kvarn user. The other commands of the scripts are the
// real ones of the system.
func fakeTools(dir string) (env []string, log string) {
	bin := filepath.Join(dir, "bin")
	Expect(os.Mkdir(bin, 0o755)).To(Succeed())
	log = filepath.Join(dir, "calls.log")
	for _, name := range []string{"chown", "tar"} {
		script := "#!/bin/sh\necho " + name + " \"$@\" >> '" + log + "'\n"
		Expect(os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755)).To(Succeed())
	}
	return append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH")), log
}

// calls returns the lines of the log that fakeTools writes.
func calls(log string) []string {
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred())
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// The scripts run as root in the guest. Here they run as the user of the
// test. The refusals do not depend on the user, because they stop before the
// script changes anything, and fakeTools records what root would chown and
// extract.
var _ = Describe("cacheRestoreScript", func() {
	var root, home, tarball string
	var env []string
	var log string

	BeforeEach(func() {
		var err error
		root, err = filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		home = filepath.Join(root, "home")
		Expect(os.Mkdir(home, 0o755)).To(Succeed())
		tarball = filepath.Join(root, "cache.tar.zst")
		Expect(os.WriteFile(tarball, []byte("tar"), 0o600)).To(Succeed())
		env, log = fakeTools(root)
	})

	run := func(target string, dirs ...string) (int, string) {
		cmd := exec.Command("sh", append([]string{"-c", cacheRestoreScript, "sh", tarball, target}, dirs...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			var ee *exec.ExitError
			Expect(errors.As(err, &ee)).To(BeTrue(), string(out))
		}
		return cmd.ProcessState.ExitCode(), string(out)
	}

	It("gives the kvarn user only the directories that it makes", func() {
		Expect(os.Mkdir(filepath.Join(home, ".cache"), 0o755)).To(Succeed())
		target := filepath.Join(home, ".cache", "nix")

		code, out := run(target, filepath.Join(home, ".cache"), target)
		Expect(code).To(Equal(0), out)
		Expect(target).To(BeADirectory())
		Expect(calls(log)).To(Equal([]string{
			"chown -h kvarn:kvarn -- " + target,
			"tar -C " + target + " --zstd --owner=kvarn --group=kvarn -xf " + tarball,
		}))
		Expect(tarball).NotTo(BeAnExistingFile())
	})

	It("does not change the owner of a directory that exists", func() {
		target := filepath.Join(home, "etc")
		Expect(os.Mkdir(target, 0o755)).To(Succeed())

		code, out := run(target, target)
		Expect(code).To(Equal(0), out)
		Expect(calls(log)).To(Equal([]string{
			"tar -C " + target + " --zstd --owner=kvarn --group=kvarn -xf " + tarball,
		}))
	})

	It("does not make missing parents that it was not given", func() {
		target := filepath.Join(root, "missing", "leaf")

		code, _ := run(target, target)
		Expect(code).NotTo(Equal(0))
		Expect(filepath.Join(root, "missing")).NotTo(BeAnExistingFile())
		Expect(calls(log)).To(BeEmpty())
	})

	It("refuses a target below a symlink that root does not own", func() {
		outside := filepath.Join(root, "outside")
		Expect(os.Mkdir(outside, 0o755)).To(Succeed())
		Expect(os.Symlink(outside, filepath.Join(home, ".cache"))).To(Succeed())
		target := filepath.Join(home, ".cache", "nix")

		code, out := run(target, filepath.Join(home, ".cache"), target)
		Expect(code).To(Equal(refusedCacheSymlink))
		Expect(out).To(ContainSubstring("is a symlink that root does not own"))
		Expect(filepath.Join(outside, "nix")).NotTo(BeAnExistingFile())
		Expect(calls(log)).To(BeEmpty())
	})

	It("refuses a target with a symlink below it that root does not own", func() {
		target := filepath.Join(home, "workspace", "node_modules")
		Expect(os.MkdirAll(filepath.Join(target, "pkg"), 0o755)).To(Succeed())
		Expect(os.Symlink(root, filepath.Join(target, "pkg", "escape"))).To(Succeed())

		code, out := run(target, filepath.Join(home, "workspace"), target)
		Expect(code).To(Equal(refusedCacheSymlink))
		Expect(out).To(ContainSubstring("escape is a symlink that root does not own"))
		Expect(calls(log)).To(BeEmpty())
	})
})

var _ = Describe("cacheSaveScript", func() {
	var root, home string
	var env []string
	var log string

	BeforeEach(func() {
		var err error
		root, err = filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		home = filepath.Join(root, "home")
		Expect(os.Mkdir(home, 0o755)).To(Succeed())
		env, log = fakeTools(root)
	})

	run := func(dir string) (int, string) {
		cmd := exec.Command("sh", "-c", cacheSaveScript, "sh", dir, filepath.Join(root, "out.tar.zst"))
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		return cmd.ProcessState.ExitCode(), string(out)
	}

	It("archives a directory", func() {
		dir := filepath.Join(home, ".cache", "go-build")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())

		code, out := run(dir)
		Expect(code).To(Equal(0), out)
		Expect(calls(log)).To(Equal([]string{
			"tar -C " + dir + " --zstd -cf " + filepath.Join(root, "out.tar.zst") + " .",
		}))
	})

	It("refuses a cache directory that is a symlink root does not own", func() {
		Expect(os.Symlink(root, filepath.Join(home, "go"))).To(Succeed())

		code, out := run(filepath.Join(home, "go"))
		Expect(code).To(Equal(refusedCacheSymlink))
		Expect(out).To(ContainSubstring("is a symlink that root does not own"))
		Expect(calls(log)).To(BeEmpty())
	})

	It("refuses a cache directory below a symlink that root does not own", func() {
		Expect(os.Mkdir(filepath.Join(root, "outside"), 0o755)).To(Succeed())
		Expect(os.Symlink(filepath.Join(root, "outside"), filepath.Join(home, ".cache"))).To(Succeed())
		Expect(os.Mkdir(filepath.Join(root, "outside", "pip"), 0o755)).To(Succeed())

		code, _ := run(filepath.Join(home, ".cache", "pip"))
		Expect(code).To(Equal(refusedCacheSymlink))
		Expect(calls(log)).To(BeEmpty())
	})
})
