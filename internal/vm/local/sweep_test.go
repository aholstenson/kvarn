package local_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

var _ = Describe("SweepLegacyVMFiles", func() {
	var dir string

	write := func(name string) string {
		path := filepath.Join(dir, name)
		Expect(os.WriteFile(path, []byte("x"), 0o600)).To(Succeed())
		return path
	}

	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
	})

	It("removes every file an older version left in the temp directory", func() {
		// The disk file carries the prefix and the rest are derived from its
		// name, which is what lets two patterns cover all of them.
		leftovers := []string{
			write("kvarn-disk-123.qcow2"),
			write("kvarn-disk-123.qcow2.cidata.iso"),
			write("kvarn-disk-123.qcow2.qmp"),
			write("kvarn-disk-456.img"),
			write("kvarn-disk-456.img.nvram"),
			write("kvarn-ovmf-vars-789.fd"),
		}

		local.SweepLegacyVMFiles(dir)

		for _, path := range leftovers {
			Expect(exists(path)).To(BeFalse(), "expected %s to be swept", path)
		}
	})

	It("leaves files it does not own alone", func() {
		keep := []string{
			write("disk.qcow2"),
			write("kvarn-run-1-aa"),
			write("kvarn-sessions.db"),
			write("some-other-tool.img"),
		}

		local.SweepLegacyVMFiles(dir)

		for _, path := range keep {
			Expect(exists(path)).To(BeTrue(), "expected %s to survive", path)
		}
	})

	It("leaves a snapshot directory in the temp directory alone", func() {
		snap := filepath.Join(dir, "session-snapshot")
		Expect(os.Mkdir(snap, 0o700)).To(Succeed())
		disk := filepath.Join(snap, "disk.img")
		Expect(os.WriteFile(disk, []byte("x"), 0o600)).To(Succeed())

		local.SweepLegacyVMFiles(dir)

		Expect(exists(disk)).To(BeTrue())
	})

	It("is a no-op on a directory with nothing to sweep", func() {
		Expect(func() { local.SweepLegacyVMFiles(dir) }).NotTo(Panic())
	})
})
