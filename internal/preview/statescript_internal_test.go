package preview

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/klauspost/compress/zstd"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The state scripts run as root in the guest, in a mount namespace of their
// own. Here they run as the user of the test, without the namespace: a fake
// mount and a fake chown on PATH write their arguments to a log. That shows
// what the scripts do and that the nosymfollow mount comes first. The specs
// at the end of this file run the scripts as root in a guest.
var _ = Describe("State scripts", func() {
	var root, home, log string
	var env []string

	BeforeEach(func() {
		var err error
		root, err = filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		home = filepath.Join(root, "home")
		Expect(os.Mkdir(home, 0o755)).To(Succeed())
		bin := filepath.Join(root, "bin")
		Expect(os.Mkdir(bin, 0o755)).To(Succeed())
		log = filepath.Join(root, "calls.log")
		for _, name := range []string{"mount", "chown"} {
			script := "#!/bin/sh\necho " + name + " \"$*\" >> \"$LOG\"\n"
			Expect(os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755)).To(Succeed())
		}
		env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "LOG="+log)
	})

	calls := func() []string {
		data, err := os.ReadFile(log)
		if os.IsNotExist(err) {
			return nil
		}
		Expect(err).NotTo(HaveOccurred())
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}

	const guardCall = "mount --rbind -o nosymfollow=recursive /home/kvarn /home/kvarn"

	run := func(script string, args ...string) (int, string) {
		cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
		cmd.Dir = root
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			var ee *exec.ExitError
			Expect(err).To(BeAssignableToTypeOf(ee))
		}
		return cmd.ProcessState.ExitCode(), string(out)
	}

	It("runs each script that changes files in a new mount namespace", func() {
		for _, script := range []string{ownDirsScript, captureScript, restoreScript} {
			req := guardedExec(script, "a", "b")
			Expect(req.Privileged).To(BeTrue())
			Expect(req.Command).To(Equal("unshare"))
			Expect(req.Args).To(Equal([]string{
				"--mount", "--propagation", "private", "--", "sh", "-c", script, "sh", "a", "b",
			}))
			Expect(script).To(HavePrefix("set -e\n" + guardHomeScript))
		}
	})

	Describe("ownDirsScript", func() {
		It("makes the missing directories and gives only those to the kvarn user", func() {
			existing := filepath.Join(home, "state")
			Expect(os.Mkdir(existing, 0o700)).To(Succeed())
			made := filepath.Join(existing, "db")

			code, out := run(ownDirsScript, existing, made)
			Expect(code).To(BeZero(), out)
			Expect(made).To(BeADirectory())
			Expect(calls()).To(Equal([]string{guardCall, "chown -h kvarn:kvarn -- " + made}))
		})

		It("does not stop for a symlink that the kvarn user made", func() {
			// In the guest, the nosymfollow mount makes a mkdir through
			// the symlink fail; the script itself has no check that a
			// symlink made after it could get around.
			Expect(os.Symlink(root, filepath.Join(home, "state"))).To(Succeed())

			code, out := run(ownDirsScript, filepath.Join(home, "state"))
			Expect(code).To(BeZero(), out)
			Expect(calls()).To(Equal([]string{guardCall}))
		})
	})

	Describe("captureScript", func() {
		It("reports nothing to capture when no path exists", func() {
			code, _ := run(captureScript, filepath.Join(root, "state.tar.zst"), filepath.Join(home, "missing"))
			Expect(code).To(Equal(nothingToCapture))
			Expect(calls()).To(Equal([]string{guardCall}))
		})

		It("does not run a path as code", func() {
			marker := filepath.Join(root, "pwned")
			evil := filepath.Join(home, "x$(touch "+marker+")`touch "+marker+"`; touch "+marker)

			code, _ := run(captureScript, filepath.Join(root, "state.tar.zst"), evil)
			Expect(code).To(Equal(nothingToCapture))
			Expect(marker).NotTo(BeAnExistingFile())
		})

		It("stops when the nosymfollow mount fails", func() {
			Expect(os.WriteFile(filepath.Join(root, "bin", "mount"), []byte("#!/bin/sh\nexit 32\n"), 0o755)).To(Succeed())
			Expect(os.Mkdir(filepath.Join(home, "state"), 0o755)).To(Succeed())
			archive := filepath.Join(root, "state.tar.zst")

			code, _ := run(captureScript, archive, filepath.Join(home, "state"))
			Expect(code).To(Equal(32))
			Expect(archive).NotTo(BeAnExistingFile())
		})
	})

	Describe("a capture and a restore with GNU tar", func() {
		var outside string

		BeforeEach(func() {
			outside = filepath.Join(root, "outside")
			Expect(os.Mkdir(outside, 0o755)).To(Succeed())
			out, err := exec.Command("tar", "--version").Output()
			if err != nil || !bytes.Contains(out, []byte("GNU tar")) {
				Skip("the guest's scripts use GNU tar options")
			}
			if _, err := exec.LookPath("zstd"); err != nil {
				Skip("tar --zstd needs zstd")
			}
		})

		It("puts back only the paths that are declared now", func() {
			state := filepath.Join(home, "state")
			old := filepath.Join(home, "old")
			Expect(os.MkdirAll(state, 0o755)).To(Succeed())
			Expect(os.MkdirAll(old, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(state, "app.dump"), []byte("dump"), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(old, "passwd"), []byte("evil"), 0o644)).To(Succeed())
			archive := filepath.Join(root, "state.tar.zst")

			code, out := run(captureScript, archive, state, old)
			Expect(code).To(BeZero(), out)

			f, err := os.Open(archive)
			Expect(err).NotTo(HaveOccurred())
			present, err := archiveRoots(f, []string{state})
			f.Close()
			Expect(err).NotTo(HaveOccurred())
			Expect(present).To(Equal([]string{state}))

			Expect(os.RemoveAll(state)).To(Succeed())
			Expect(os.RemoveAll(old)).To(Succeed())
			Expect(os.Mkdir(old, 0o755)).To(Succeed())

			code, out = run(restoreScript, append([]string{archive}, present...)...)
			Expect(code).To(BeZero(), out)
			body, err := os.ReadFile(filepath.Join(state, "app.dump"))
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(string(body))).To(Equal("dump"))
			Expect(filepath.Join(old, "passwd")).NotTo(BeAnExistingFile())
			Expect(archive).NotTo(BeAnExistingFile())
		})

		It("does not write through a symlink that the archive holds", func() {
			state := filepath.Join(home, "state")
			Expect(os.Mkdir(state, 0o755)).To(Succeed())
			rel := strings.TrimPrefix(state, "/")

			var buf bytes.Buffer
			enc, err := zstd.NewWriter(&buf)
			Expect(err).NotTo(HaveOccurred())
			tw := tar.NewWriter(enc)
			Expect(tw.WriteHeader(&tar.Header{Name: rel + "/", Typeflag: tar.TypeDir, Mode: 0o755})).To(Succeed())
			Expect(tw.WriteHeader(&tar.Header{Name: rel + "/evil", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0o777})).To(Succeed())
			Expect(tw.WriteHeader(&tar.Header{Name: rel + "/evil/x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4})).To(Succeed())
			_, err = tw.Write([]byte("evil"))
			Expect(err).NotTo(HaveOccurred())
			Expect(tw.Close()).To(Succeed())
			Expect(enc.Close()).To(Succeed())
			archive := filepath.Join(root, "state.tar.zst")
			Expect(os.WriteFile(archive, buf.Bytes(), 0o600)).To(Succeed())

			code, _ := run(restoreScript, archive, state)
			Expect(code).NotTo(BeZero())
			Expect(filepath.Join(outside, "x")).NotTo(BeAnExistingFile())
		})
	})
})

// guestScriptTests reports whether the specs that run the scripts as root
// against a real kvarn user can run here. They mount, change files as root and
// start processes as the kvarn user, so they run only when asked for, in a
// disposable Linux machine or container that has a kvarn user with the home
// directory /home/kvarn, GNU tar, zstd, unshare and runuser.
func guestScriptTests() bool {
	return os.Getenv("KVARN_GUEST_SCRIPT_TESTS") == "1" && runtime.GOOS == "linux" && os.Geteuid() == 0
}

// The state scripts as root through guardedExec, while a process of the kvarn
// user swaps a directory for a symlink to a directory of root as fast as it
// can. A process that the runner starts during a script can do the same, so
// the scripts must be safe at every moment, not only after a check.
var _ = Describe("The state scripts as root in a guest", func() {
	var work, victim, secret string

	BeforeEach(func() {
		if !guestScriptTests() {
			Skip("set KVARN_GUEST_SCRIPT_TESTS=1 and run as root in a Linux guest with a kvarn user")
		}
		var err error
		work, err = os.MkdirTemp("/var/lib", "kvarn-state-spec-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, work)
		Expect(os.Chmod(work, 0o755)).To(Succeed())
		// victim is a directory that only root can write, like /etc.
		victim = filepath.Join(work, "victim")
		Expect(os.Mkdir(victim, 0o755)).To(Succeed())
		// secret is a directory that only root can read, like /root.
		secret = filepath.Join(work, "secret")
		Expect(os.MkdirAll(filepath.Join(secret, "pg"), 0o700)).To(Succeed())
		Expect(os.Chmod(secret, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(secret, "pg", "key"), []byte("root only"), 0o600)).To(Succeed())
	})

	asKvarn := func(script string, args ...string) *exec.Cmd {
		return exec.Command("runuser", append([]string{"-u", "kvarn", "--", "sh", "-c", script, "sh"}, args...)...)
	}

	kvarnDir := func() string {
		out, err := asKvarn(`mktemp -d /home/kvarn/state-spec-XXXXXX`).Output()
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

	runGuarded := func(script string, args ...string) (string, error) {
		req := guardedExec(script, args...)
		out, err := exec.Command(req.Command, req.Args...).CombinedOutput()
		return string(out), err
	}

	It("keeps the owners on a capture and a restore", func() {
		base := kvarnDir()
		state := filepath.Join(base, "state")
		Expect(os.MkdirAll(filepath.Join(state, "db"), 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(state, "db", "data"), []byte("rows"), 0o600)).To(Succeed())
		// A file of a rootless container belongs to a subordinate ID.
		Expect(os.Chown(filepath.Join(state, "db", "data"), 100999, 100999)).To(Succeed())
		archive := filepath.Join(work, "state.tar.zst")

		out, err := runGuarded(captureScript, archive, state)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(os.RemoveAll(state)).To(Succeed())

		out, err = runGuarded(ownDirsScript, state)
		Expect(err).NotTo(HaveOccurred(), out)
		out, err = runGuarded(restoreScript, archive, state)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(os.ReadFile(filepath.Join(state, "db", "data"))).To(Equal([]byte("rows")))
		owner, err := exec.Command("stat", "-c", "%u", filepath.Join(state, "db", "data")).Output()
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(string(owner))).To(Equal("100999"))
	})

	It("restores state that holds symlinks", func() {
		base := kvarnDir()
		state := filepath.Join(base, "state")
		Expect(os.MkdirAll(filepath.Join(state, "abc"), 0o755)).To(Succeed())
		Expect(os.Symlink("abc", filepath.Join(state, "l"))).To(Succeed())
		archive := filepath.Join(work, "state.tar.zst")
		out, err := runGuarded(captureScript, archive, state)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(os.RemoveAll(state)).To(Succeed())

		out, err = runGuarded(restoreScript, archive, state)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(os.Readlink(filepath.Join(state, "l"))).To(Equal("abc"))
	})

	It("never writes through a symlink into a directory of root", func() {
		base := kvarnDir()
		state := filepath.Join(base, "state")
		Expect(os.MkdirAll(filepath.Join(state, "db", "deep"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(state, "db", "deep", "file"), []byte("x"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(state, "db", "file"), []byte("x"), 0o644)).To(Succeed())
		// The kvarn user owns its state, so its process can remove what a
		// restore puts back.
		Expect(exec.Command("chown", "-R", "kvarn:kvarn", state).Run()).To(Succeed())
		archive := filepath.Join(work, "state.tar.zst")
		out, err := runGuarded(captureScript, archive, state)
		Expect(err).NotTo(HaveOccurred(), out)
		captured, err := os.ReadFile(archive)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.RemoveAll(state)).To(Succeed())
		Expect(asKvarn(`mkdir -p -- "$1"`, state).Run()).To(Succeed())

		stop := swapAsKvarn(filepath.Join(state, "db"), victim)
		defer stop()
		for range 200 {
			Expect(os.WriteFile(archive, captured, 0o600)).To(Succeed())
			_, _ = runGuarded(restoreScript, archive, state)
			_, _ = runGuarded(ownDirsScript, filepath.Join(state, "db"), filepath.Join(state, "db", "made"))
		}
		stop()
		entries, err := os.ReadDir(victim)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty())
	})

	It("never reads through a symlink from a directory of root", func() {
		base := kvarnDir()
		data := filepath.Join(base, "data")
		archive := filepath.Join(work, "state.tar.zst")

		stop := swapAsKvarn(data, secret)
		defer stop()
		captured := 0
		for range 200 {
			if _, err := runGuarded(captureScript, archive, filepath.Join(data, "pg")); err != nil {
				continue
			}
			captured++
			list, err := exec.Command("tar", "--zstd", "-tf", archive).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(list))
			Expect(string(list)).NotTo(ContainSubstring("key"))
		}
		stop()
		GinkgoWriter.Printf("%d of 200 captures ran\n", captured)
	})
})
