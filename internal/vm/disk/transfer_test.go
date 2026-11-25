package disk_test

import (
	"bytes"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/disk"
)

var _ = Describe("file transfer", func() {
	var dir string

	// writeSparse writes a file with data at the start, a hole in the middle
	// and data plus a trailing hole at the end, which is the shape of a raw VM
	// disk.
	writeSparse := func(path string) []byte {
		size := 5 << 20
		want := make([]byte, size)
		copy(want, []byte("boot sector"))
		copy(want[3<<20:], []byte("written block"))

		f, err := os.Create(path)
		Expect(err).NotTo(HaveOccurred())
		_, err = f.WriteAt([]byte("boot sector"), 0)
		Expect(err).NotTo(HaveOccurred())
		_, err = f.WriteAt([]byte("written block"), 3<<20)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Truncate(int64(size))).To(Succeed())
		Expect(f.Close()).To(Succeed())
		return want
	}

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
	})

	Describe("CopySparse", func() {
		It("copies the contents and the size", func() {
			src := filepath.Join(dir, "src.img")
			want := writeSparse(src)
			dst := filepath.Join(dir, "dst.img")

			Expect(disk.CopySparse(src, dst)).To(Succeed())

			got, err := os.ReadFile(dst)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(got)).To(Equal(len(want)))
			Expect(bytes.Equal(got, want)).To(BeTrue())
		})

		It("refuses to overwrite an existing file", func() {
			src := filepath.Join(dir, "src.img")
			writeSparse(src)
			dst := filepath.Join(dir, "dst.img")
			Expect(os.WriteFile(dst, []byte("keep"), 0o600)).To(Succeed())

			Expect(disk.CopySparse(src, dst)).NotTo(Succeed())
			Expect(os.ReadFile(dst)).To(Equal([]byte("keep")))
		})
	})

	Describe("MoveFile", func() {
		It("moves the file and removes the source", func() {
			src := filepath.Join(dir, "src.img")
			want := writeSparse(src)
			dst := filepath.Join(dir, "dst.img")

			Expect(disk.MoveFile(src, dst)).To(Succeed())

			Expect(src).NotTo(BeAnExistingFile())
			got, err := os.ReadFile(dst)
			Expect(err).NotTo(HaveOccurred())
			Expect(bytes.Equal(got, want)).To(BeTrue())
		})

		It("refuses to replace an existing file", func() {
			src := filepath.Join(dir, "src.img")
			writeSparse(src)
			dst := filepath.Join(dir, "dst.img")
			Expect(os.WriteFile(dst, []byte("keep"), 0o600)).To(Succeed())

			Expect(disk.MoveFile(src, dst)).NotTo(Succeed())
			Expect(src).To(BeAnExistingFile())
			Expect(os.ReadFile(dst)).To(Equal([]byte("keep")))
		})
	})

	Describe("CloneOrCopy", func() {
		It("leaves the source in place", func() {
			src := filepath.Join(dir, "src.img")
			want := writeSparse(src)
			dst := filepath.Join(dir, "dst.img")

			Expect(disk.CloneOrCopy(src, dst)).To(Succeed())

			Expect(src).To(BeAnExistingFile())
			got, err := os.ReadFile(dst)
			Expect(err).NotTo(HaveOccurred())
			Expect(bytes.Equal(got, want)).To(BeTrue())
		})
	})
})
