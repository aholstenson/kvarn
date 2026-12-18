package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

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

// fakeTools puts a runuser, a mkdir and a tar on PATH, so the cache scripts
// can run as the user of the test, who cannot switch to the kvarn user.
//
//   - runuser accepts only "-u kvarn --", writes the command to the log and
//     runs it with KVARN_TEST_USER=kvarn, which marks what runs as the kvarn
//     user.
//   - mkdir writes its arguments and the user to the log and runs the real
//     mkdir.
//   - tar writes its arguments and the user to the log. An extraction copies
//     stdin to tar.stdin. An archive writes "archive" to stdout. TAR_EXIT
//     makes it fail.
//
// So the log shows which user each command ran as, and what root gave to tar.
func fakeTools(dir string) (env []string, log string) {
	bin := filepath.Join(dir, "bin")
	Expect(os.Mkdir(bin, 0o755)).To(Succeed())
	log = filepath.Join(dir, "calls.log")
	realMkdir, err := exec.LookPath("mkdir")
	Expect(err).NotTo(HaveOccurred())
	tools := map[string]string{
		"runuser": `if [ "$1" != -u ] || [ "$2" != kvarn ] || [ "$3" != -- ]; then
	echo "runuser: unexpected arguments: $*" >&2
	exit 125
fi
shift 3
KVARN_TEST_USER=kvarn exec "$@"
`,
		"mkdir": `echo "mkdir[${KVARN_TEST_USER:-root}] $*" >> "$LOG"
exec '` + realMkdir + `' "$@"
`,
		"tar": `echo "tar[${KVARN_TEST_USER:-root}] $*" >> "$LOG"
case " $* " in
*" -xf - "*) cat > "$(dirname "$LOG")/tar.stdin" ;;
*" -cf - "*) printf archive ;;
esac
exit "${TAR_EXIT:-0}"
`,
	}
	for name, body := range tools {
		Expect(os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755)).To(Succeed())
	}
	return append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "LOG="+log), log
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

// runScript runs a cache script with args and returns its exit code and
// output.
func runScript(env []string, script string, args ...string) (int, string) {
	cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		Expect(errors.As(err, &ee)).To(BeTrue(), string(out))
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

// startSwapper starts a shell loop that replaces dir with a symlink to
// outside and back as fast as it can, the way a background process of the
// kvarn user can while a script runs. The returned function stops it.
func startSwapper(dir, outside string) func() {
	cmd := exec.Command("sh", "-c", `while :; do
	rm -rf -- "$1"; mkdir -p -- "$1"
	rm -rf -- "$1"; ln -s -- "$2" "$1"
done`, "sh", dir, outside)
	Expect(cmd.Start()).To(Succeed())
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
}

// The scripts run as root in the guest. Here they run as the user of the
// test, and fakeTools records which commands the script gave to the kvarn
// user. Root must open only the tarball; everything that uses the cache path
// runs as the kvarn user.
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
		Expect(os.WriteFile(tarball, []byte("tarball"), 0o600)).To(Succeed())
		env, log = fakeTools(root)
	})

	It("makes the target and extracts as the kvarn user from the tarball on stdin", func() {
		target := filepath.Join(home, ".cache", "nix")

		code, out := runScript(env, cacheRestoreScript, tarball, target)
		Expect(code).To(Equal(0), out)
		Expect(target).To(BeADirectory())
		Expect(calls(log)).To(Equal([]string{
			"mkdir[kvarn] -p -- " + target,
			"tar[kvarn] -C " + target + " --zstd --no-same-owner -xf -",
		}))
		Expect(os.ReadFile(filepath.Join(root, "tar.stdin"))).To(Equal([]byte("tarball")))
		Expect(tarball).NotTo(BeAnExistingFile())
	})

	It("restores into a target that holds symlinks", func() {
		// A repository can commit node_modules/.bin symlinks, and the image
		// has symlinks below the home directory. A restore must not stop
		// for them.
		outside := filepath.Join(root, "outside")
		Expect(os.Mkdir(outside, 0o755)).To(Succeed())
		target := filepath.Join(home, "workspace", "node_modules")
		Expect(os.MkdirAll(filepath.Join(target, ".bin"), 0o755)).To(Succeed())
		Expect(os.Symlink(outside, filepath.Join(target, ".bin", "tool"))).To(Succeed())

		code, out := runScript(env, cacheRestoreScript, tarball, target)
		Expect(code).To(Equal(0), out)
		Expect(calls(log)).To(ContainElement(HavePrefix("tar[kvarn] -C " + target)))
	})

	It("removes the tarball when the extraction fails", func() {
		target := filepath.Join(home, "go")

		code, _ := runScript(append(env, "TAR_EXIT=2"), cacheRestoreScript, tarball, target)
		Expect(code).To(Equal(2))
		Expect(tarball).NotTo(BeAnExistingFile())
	})

	It("does not run a path as code", func() {
		marker := filepath.Join(root, "pwned")
		evil := filepath.Join(home, "x$(touch "+marker+")`touch "+marker+"`; touch "+marker)

		code, out := runScript(env, cacheRestoreScript, tarball, evil)
		Expect(code).To(Equal(0), out)
		Expect(marker).NotTo(BeAnExistingFile())
	})

	It("never uses the cache path as root while the path changes", func() {
		outside := filepath.Join(root, "outside")
		Expect(os.Mkdir(outside, 0o755)).To(Succeed())
		parent := filepath.Join(home, ".cache")
		stop := startSwapper(parent, outside)
		defer stop()

		for range 20 {
			Expect(os.WriteFile(tarball, []byte("tarball"), 0o600)).To(Succeed())
			_, _ = runScript(env, cacheRestoreScript, tarball, filepath.Join(parent, "nix"))
		}
		stop()
		for _, line := range calls(log) {
			Expect(line).To(MatchRegexp(`^(mkdir|tar)\[kvarn\] `))
		}
	})
})

var _ = Describe("cacheSaveScript", func() {
	var root, home, tarball string
	var env []string
	var log string

	BeforeEach(func() {
		var err error
		root, err = filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		home = filepath.Join(root, "home")
		Expect(os.Mkdir(home, 0o755)).To(Succeed())
		tarball = filepath.Join(root, "out.tar.zst")
		env, log = fakeTools(root)
	})

	It("archives as the kvarn user into the tarball that root opens", func() {
		dir := filepath.Join(home, ".cache", "go-build")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())

		code, out := runScript(env, cacheSaveScript, dir, tarball)
		Expect(code).To(Equal(0), out)
		Expect(calls(log)).To(Equal([]string{
			"tar[kvarn] -C " + dir + " --zstd -cf - .",
		}))
		Expect(os.ReadFile(tarball)).To(Equal([]byte("archive")))
	})

	It("removes a partial tarball and keeps the exit code of tar", func() {
		dir := filepath.Join(home, "go")
		Expect(os.Mkdir(dir, 0o755)).To(Succeed())

		code, _ := runScript(append(env, "TAR_EXIT=2"), cacheSaveScript, dir, tarball)
		Expect(code).To(Equal(2))
		Expect(tarball).NotTo(BeAnExistingFile())
	})

	It("archives a cache directory that is a symlink as the kvarn user", func() {
		// The kvarn user can point its cache anywhere. tar follows the
		// symlink with the rights of that user only.
		outside := filepath.Join(root, "outside")
		Expect(os.Mkdir(outside, 0o755)).To(Succeed())
		Expect(os.Symlink(outside, filepath.Join(home, "go"))).To(Succeed())

		code, out := runScript(env, cacheSaveScript, filepath.Join(home, "go"), tarball)
		Expect(code).To(Equal(0), out)
		Expect(calls(log)).To(Equal([]string{
			"tar[kvarn] -C " + filepath.Join(home, "go") + " --zstd -cf - .",
		}))
	})
})

// guestScriptTests reports whether the specs that run the scripts as root
// against a real kvarn user can run here. They change files as root and
// start processes as the kvarn user, so they run only when asked for, in a
// disposable Linux machine or container that has a kvarn user with the home
// directory /home/kvarn, GNU tar, zstd and runuser.
func guestScriptTests() bool {
	return os.Getenv("KVARN_GUEST_SCRIPT_TESTS") == "1" && runtime.GOOS == "linux" && os.Geteuid() == 0
}

// The same scripts as root, with the real runuser and GNU tar, while a
// process of the kvarn user swaps the cache directory for a symlink to a
// directory that only root can read or write.
var _ = Describe("The cache scripts as root in a guest", func() {
	var work, victim, secret string

	BeforeEach(func() {
		if !guestScriptTests() {
			Skip("set KVARN_GUEST_SCRIPT_TESTS=1 and run as root in a Linux guest with a kvarn user")
		}
		var err error
		work, err = os.MkdirTemp("/var/lib", "kvarn-cache-spec-")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chmod(work, 0o700)).To(Succeed())
		victim = filepath.Join(work, "victim")
		Expect(os.Mkdir(victim, 0o777)).To(Succeed()) // root's directory; work is 0700
		secret = filepath.Join(work, "secret")
		Expect(os.Mkdir(secret, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(secret, "key"), []byte("root only"), 0o644)).To(Succeed())
		DeferCleanup(os.RemoveAll, work)
	})

	asKvarn := func(script string, args ...string) *exec.Cmd {
		return exec.Command("runuser", append([]string{"-u", "kvarn", "--", "sh", "-c", script, "sh"}, args...)...)
	}

	kvarnDir := func() string {
		out, err := asKvarn(`mktemp -d /home/kvarn/cache-spec-XXXXXX`).Output()
		Expect(err).NotTo(HaveOccurred())
		dir := strings.TrimSpace(string(out))
		DeferCleanup(os.RemoveAll, dir)
		return dir
	}

	swapAsKvarn := func(dir, target string) func() {
		cmd := asKvarn(`while :; do
	rm -rf -- "$1"; mkdir -p -- "$1"
	rm -rf -- "$1"; ln -s -- "$2" "$1"
done`, dir, target)
		// runuser runs the loop in a child process, so the whole process
		// group is stopped.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		Expect(cmd.Start()).To(Succeed())
		return func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}

	It("never writes through a symlink into a directory of root", func() {
		src := kvarnDir()
		Expect(asKvarn(`echo data > "$1/file"`, src).Run()).To(Succeed())
		tarball := filepath.Join(work, "in.tar.zst")
		Expect(exec.Command("sh", "-c", cacheSaveScript, "sh", src, tarball).Run()).To(Succeed())
		saved, err := os.ReadFile(tarball)
		Expect(err).NotTo(HaveOccurred())

		// Without the swapper the restore works, and the kvarn user owns
		// what it made.
		dst := kvarnDir()
		leaf := filepath.Join(dst, "c", "leaf")
		out, err := exec.Command("sh", "-c", cacheRestoreScript, "sh", tarball, leaf).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		Expect(os.ReadFile(filepath.Join(leaf, "file"))).To(Equal([]byte("data\n")))
		owner, err := exec.Command("stat", "-c", "%U", filepath.Join(dst, "c"), filepath.Join(leaf, "file")).Output()
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(string(owner))).To(Equal([]string{"kvarn", "kvarn"}))
		Expect(os.RemoveAll(filepath.Join(dst, "c"))).To(Succeed())

		stop := swapAsKvarn(filepath.Join(dst, "c"), victim)
		defer stop()
		for range 200 {
			Expect(os.WriteFile(tarball, saved, 0o600)).To(Succeed())
			_ = exec.Command("sh", "-c", cacheRestoreScript, "sh", tarball, leaf).Run()
		}
		stop()
		entries, err := os.ReadDir(victim)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty())
	})

	It("never reads through a symlink from a directory of root", func() {
		Expect(os.Chmod(secret, 0o700)).To(Succeed())
		src := kvarnDir()
		stop := swapAsKvarn(filepath.Join(src, "c"), secret)
		defer stop()
		tarball := filepath.Join(work, "out.tar.zst")
		for range 200 {
			if exec.Command("sh", "-c", cacheSaveScript, "sh", filepath.Join(src, "c"), tarball).Run() != nil {
				continue
			}
			list, err := exec.Command("tar", "--zstd", "-tf", tarball).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(list))
			Expect(string(list)).NotTo(ContainSubstring("key"))
		}
	})
})
