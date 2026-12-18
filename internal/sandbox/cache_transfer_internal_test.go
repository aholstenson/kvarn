package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"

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

var _ = Describe("cacheRestoreScript", func() {
	// The script runs as root in the guest. Here it runs as the user of the
	// test, which does not matter for the refusal: it stops before it
	// changes anything.
	It("refuses a target below a symlink that root does not own", func() {
		root, err := filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		outside := filepath.Join(root, "outside")
		Expect(os.Mkdir(outside, 0o755)).To(Succeed())
		home := filepath.Join(root, "home")
		Expect(os.Mkdir(home, 0o755)).To(Succeed())
		Expect(os.Symlink(outside, filepath.Join(home, ".cache"))).To(Succeed())
		target := filepath.Join(home, ".cache", "nix")

		cmd := exec.Command("sh", "-c", cacheRestoreScript, "sh",
			filepath.Join(root, "missing.tar.zst"), target, filepath.Join(home, ".cache"), target)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		Expect(err).To(BeAssignableToTypeOf(ee))
		Expect(cmd.ProcessState.ExitCode()).To(Equal(3))
		Expect(string(out)).To(ContainSubstring("is a symlink that root does not own"))
		Expect(filepath.Join(outside, "nix")).NotTo(BeAnExistingFile())
	})
})
