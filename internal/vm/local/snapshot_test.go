package local_test

import (
	"os"
	"path/filepath"
	"runtime"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

var _ = Describe("snapshot directory", func() {
	var root string

	BeforeEach(func() {
		root = GinkgoT().TempDir()
	})

	Describe("PrepareSnapshotDir", func() {
		It("creates a private directory", func() {
			dir := filepath.Join(root, "sessions", "abc")
			Expect(local.PrepareSnapshotDir(dir)).To(Succeed())

			info, err := os.Stat(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.IsDir()).To(BeTrue())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o700)))
		})

		It("accepts an empty directory", func() {
			Expect(local.PrepareSnapshotDir(root)).To(Succeed())
		})

		It("refuses a directory that holds files", func() {
			Expect(os.WriteFile(filepath.Join(root, "other"), []byte("x"), 0o600)).To(Succeed())
			Expect(local.PrepareSnapshotDir(root)).To(MatchError(ContainSubstring("not empty")))
		})

		It("refuses the temp directory itself", func() {
			Expect(local.PrepareSnapshotDir(os.TempDir())).To(MatchError(ContainSubstring("temp directory")))
		})

		It("refuses a name the stale file sweep deletes", func() {
			for _, name := range []string{"kvarn-disk-snap", "kvarn-ovmf-vars-snap", "kvarn-run-snap", "kvarn-new-snap"} {
				Expect(local.PrepareSnapshotDir(filepath.Join(root, name))).
					To(MatchError(ContainSubstring("sweep")), name)
			}
		})
	})

	Describe("manifest", func() {
		It("reads back what was written", func() {
			id, token, err := local.SnapshotManifestRoundTrip(root, "local-1", "tok", runtime.GOARCH, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(id).To(Equal("local-1"))
			Expect(token).To(Equal("tok"))

			info, err := os.Stat(filepath.Join(root, "manifest.json"))
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		})

		It("refuses a snapshot from another architecture", func() {
			_, _, err := local.SnapshotManifestRoundTrip(root, "local-1", "tok", "other", 1)
			Expect(err).To(MatchError(ContainSubstring("other")))
		})

		It("refuses an unknown format", func() {
			_, _, err := local.SnapshotManifestRoundTrip(root, "local-1", "tok", runtime.GOARCH, 99)
			Expect(err).To(MatchError(ContainSubstring("format")))
		})

		It("refuses a manifest without an id", func() {
			_, _, err := local.SnapshotManifestRoundTrip(root, "", "tok", runtime.GOARCH, 1)
			Expect(err).To(MatchError(ContainSubstring("incomplete")))
		})
	})

	Describe("RemoveSnapshot", func() {
		It("removes the snapshot files and the empty directory", func() {
			dir := filepath.Join(root, "snap")
			Expect(os.Mkdir(dir, 0o700)).To(Succeed())
			for _, name := range []string{"manifest.json", "state.vzvmsave", "disk.img", "ca.key"} {
				Expect(os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600)).To(Succeed())
			}

			Expect(local.RemoveSnapshot(dir)).To(Succeed())
			Expect(dir).NotTo(BeADirectory())
		})

		It("removes the files of a QEMU snapshot", func() {
			dir := filepath.Join(root, "snap")
			Expect(os.Mkdir(dir, 0o700)).To(Succeed())
			for _, name := range []string{"manifest.json", "state.qemu", "disk.qcow2", "seed.iso", "nvram", "ca.crt", "ca.key"} {
				Expect(os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600)).To(Succeed())
			}

			Expect(local.RemoveSnapshot(dir)).To(Succeed())
			Expect(dir).NotTo(BeADirectory())
		})

		It("keeps files it does not own", func() {
			dir := filepath.Join(root, "snap")
			Expect(os.Mkdir(dir, 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "disk.img"), []byte("x"), 0o600)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("keep"), 0o600)).To(Succeed())

			Expect(local.RemoveSnapshot(dir)).To(Succeed())
			Expect(filepath.Join(dir, "disk.img")).NotTo(BeAnExistingFile())
			Expect(filepath.Join(dir, "notes.txt")).To(BeAnExistingFile())
		})
	})
})
