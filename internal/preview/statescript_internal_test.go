package preview

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The state scripts run as root in the guest. Here they run as the user of
// the test. That does not matter for a refusal: the scripts stop before they
// change anything, and a symlink that the test makes is not owned by root,
// the same as a symlink of the kvarn user in the guest.
var _ = Describe("State scripts", func() {
	var root, outside, home string

	BeforeEach(func() {
		var err error
		root, err = filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		outside = filepath.Join(root, "outside")
		Expect(os.Mkdir(outside, 0o755)).To(Succeed())
		home = filepath.Join(root, "home")
		Expect(os.Mkdir(home, 0o755)).To(Succeed())
	})

	// skipAsRoot skips a spec that needs a symlink that root does not own.
	skipAsRoot := func() {
		if os.Geteuid() == 0 {
			Skip("a symlink that root makes is one the scripts trust")
		}
	}

	run := func(script string, args ...string) (int, string) {
		cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			var ee *exec.ExitError
			Expect(err).To(BeAssignableToTypeOf(ee))
		}
		return cmd.ProcessState.ExitCode(), string(out)
	}

	Describe("ownDirsScript", func() {
		It("refuses a directory below a symlink that root does not own", func() {
			skipAsRoot()
			Expect(os.Symlink(outside, filepath.Join(home, "state"))).To(Succeed())

			code, out := run(ownDirsScript, filepath.Join(home, "state", "db"))
			Expect(code).To(Equal(refusedSymlink))
			Expect(out).To(ContainSubstring("is a symlink that root does not own"))
			Expect(filepath.Join(outside, "db")).NotTo(BeAnExistingFile())
		})

		It("refuses a directory that is itself such a symlink", func() {
			skipAsRoot()
			Expect(os.Symlink(outside, filepath.Join(home, "state"))).To(Succeed())

			code, _ := run(ownDirsScript, filepath.Join(home, "state"))
			Expect(code).To(Equal(refusedSymlink))
		})

		It("leaves a directory that exists as it is", func() {
			// The test user cannot give a directory to kvarn, so a success
			// shows that the script did not try.
			dir := filepath.Join(home, "state")
			Expect(os.Mkdir(dir, 0o700)).To(Succeed())

			code, out := run(ownDirsScript, dir)
			Expect(code).To(BeZero(), out)
		})
	})

	Describe("captureScript", func() {
		It("refuses a path below a symlink that root does not own", func() {
			skipAsRoot()
			Expect(os.Mkdir(filepath.Join(outside, "secret"), 0o700)).To(Succeed())
			Expect(os.Symlink(outside, filepath.Join(home, "data"))).To(Succeed())
			archive := filepath.Join(root, "state.tar.zst")

			code, out := run(captureScript, archive, filepath.Join(home, "data", "secret"))
			Expect(code).To(Equal(refusedSymlink))
			Expect(out).To(ContainSubstring("is a symlink that root does not own"))
			Expect(archive).NotTo(BeAnExistingFile())
		})

		It("reports nothing to capture when no path exists", func() {
			code, _ := run(captureScript, filepath.Join(root, "state.tar.zst"), filepath.Join(home, "missing"))
			Expect(code).To(Equal(nothingToCapture))
		})

		It("does not run a path as code", func() {
			marker := filepath.Join(root, "pwned")
			evil := filepath.Join(home, "x$(touch "+marker+")`touch "+marker+"`; touch "+marker)

			code, _ := run(captureScript, filepath.Join(root, "state.tar.zst"), evil)
			Expect(code).To(Equal(nothingToCapture))
			Expect(marker).NotTo(BeAnExistingFile())
		})
	})

	Describe("restoreScript", func() {
		var archive string

		BeforeEach(func() {
			archive = filepath.Join(root, "state.tar.zst")
			Expect(os.WriteFile(archive, []byte("not read"), 0o600)).To(Succeed())
		})

		It("refuses a path below a symlink that root does not own", func() {
			skipAsRoot()
			Expect(os.Symlink(outside, filepath.Join(home, "data"))).To(Succeed())

			code, out := run(restoreScript, archive, filepath.Join(home, "data", "pg"))
			Expect(code).To(Equal(refusedSymlink))
			Expect(out).To(ContainSubstring("is a symlink that root does not own"))
			Expect(filepath.Join(outside, "pg")).NotTo(BeAnExistingFile())
		})

		It("refuses a path that holds a symlink that root does not own", func() {
			skipAsRoot()
			data := filepath.Join(home, "data")
			Expect(os.Mkdir(data, 0o755)).To(Succeed())
			Expect(os.Symlink(outside, filepath.Join(data, "etc"))).To(Succeed())

			code, out := run(restoreScript, archive, data)
			Expect(code).To(Equal(refusedSymlink))
			Expect(out).To(ContainSubstring(filepath.Join(data, "etc")))
		})
	})

	Describe("a capture and a restore with GNU tar", func() {
		BeforeEach(func() {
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
