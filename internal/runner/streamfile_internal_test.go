package runner

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// chunks returns a next function for receiveToFile that gives each chunk in
// turn and then io.EOF.
func chunks(data ...string) func() ([]byte, error) {
	return func() ([]byte, error) {
		if len(data) == 0 {
			return nil, io.EOF
		}
		d := data[0]
		data = data[1:]
		return []byte(d), nil
	}
}

func inodeOf(info os.FileInfo) uint64 {
	GinkgoHelper()
	st, ok := info.Sys().(*syscall.Stat_t)
	Expect(ok).To(BeTrue())
	return uint64(st.Ino)
}

var _ = Describe("streamed files", func() {
	var (
		dir     string
		outside string
	)

	BeforeEach(func() {
		// The temporary directory can be below a symlink (/var on macOS),
		// and a streamed path must not go through one.
		root, err := filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		dir = filepath.Join(root, "transfer")
		Expect(os.Mkdir(dir, 0o755)).To(Succeed())
		outside = filepath.Join(root, "secret")
		Expect(os.Mkdir(outside, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(outside, "key"), []byte("root only"), 0o600)).To(Succeed())

		prev := chownStreamed
		DeferCleanup(func() { chownStreamed = prev })
		chownStreamed = func(*os.File) {}
	})

	Describe("upload to the host", func() {
		It("opens a regular file", func() {
			path := filepath.Join(dir, "export.bundle")
			Expect(os.WriteFile(path, []byte("bundle"), 0o640)).To(Succeed())

			f, info, err := openStreamSource(path)
			Expect(err).NotTo(HaveOccurred())
			defer f.Close()
			Expect(info.Size()).To(Equal(int64(6)))
			Expect(io.ReadAll(f)).To(Equal([]byte("bundle")))
		})

		It("refuses a symlink in place of the file", func() {
			path := filepath.Join(dir, "export.bundle")
			Expect(os.Symlink(filepath.Join(outside, "key"), path)).To(Succeed())

			_, _, err := openStreamSource(path)
			Expect(err).To(MatchError(ContainSubstring("symlink")))
		})

		It("refuses a symlinked directory above the file", func() {
			link := filepath.Join(dir, "work")
			Expect(os.Symlink(outside, link)).To(Succeed())

			_, _, err := openStreamSource(filepath.Join(link, "key"))
			Expect(err).To(MatchError(ContainSubstring("symlink")))
		})

		It("refuses a hard link", func() {
			path := filepath.Join(dir, "export.bundle")
			Expect(os.Link(filepath.Join(outside, "key"), path)).To(Succeed())

			_, _, err := openStreamSource(path)
			Expect(err).To(MatchError(ContainSubstring("links")))
		})

		It("refuses a FIFO without waiting for a writer", func() {
			path := filepath.Join(dir, "export.bundle")
			Expect(syscall.Mkfifo(path, 0o644)).To(Succeed())

			done := make(chan error, 1)
			go func() {
				_, _, err := openStreamSource(path)
				done <- err
			}()
			Eventually(done, 5*time.Second).Should(Receive(MatchError(ContainSubstring("not a regular file"))))
		})

		It("refuses a path that is not absolute and clean", func() {
			_, _, err := openStreamSource("transfer/export.bundle")
			Expect(err).To(MatchError(ContainSubstring("absolute, clean")))
			_, _, err = openStreamSource(dir + "/../secret/key")
			Expect(err).To(MatchError(ContainSubstring("absolute, clean")))
		})
	})

	Describe("the component walk", func() {
		// openNoFollow uses the walk on systems without openat2, so it must
		// refuse the same paths.
		It("opens a file below real directories", func() {
			path := filepath.Join(dir, "file")
			Expect(os.WriteFile(path, []byte("x"), 0o644)).To(Succeed())

			fd, err := openWalk(path, syscall.O_RDONLY, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(syscall.Close(fd)).To(Succeed())
		})

		It("refuses a symlink in place of the file or of a directory", func() {
			Expect(os.Symlink(filepath.Join(outside, "key"), filepath.Join(dir, "file"))).To(Succeed())
			Expect(os.Symlink(outside, filepath.Join(dir, "work"))).To(Succeed())

			_, err := openWalk(filepath.Join(dir, "file"), syscall.O_RDONLY, 0)
			Expect(err).To(HaveOccurred())
			_, err = openWalk(filepath.Join(dir, "work", "key"), syscall.O_RDONLY, 0)
			Expect(err).To(HaveOccurred())
			_, err = openWalk(filepath.Join(dir, "work", "new"), syscall.O_WRONLY|syscall.O_CREAT, 0o644)
			Expect(err).To(HaveOccurred())
			Expect(filepath.Join(outside, "new")).NotTo(BeAnExistingFile())
		})
	})

	Describe("download from the host", func() {
		It("writes a new file and gives it to the kvarn user", func() {
			var owned []uint64
			chownStreamed = func(f *os.File) {
				info, err := f.Stat()
				Expect(err).NotTo(HaveOccurred())
				owned = append(owned, inodeOf(info))
			}
			path := filepath.Join(dir, "import.bundle")

			n, err := receiveToFile(path, 0o644, chunks("bun", "dle"))
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(int64(6)))
			Expect(os.ReadFile(path)).To(Equal([]byte("bundle")))
			info, err := os.Stat(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(owned).To(Equal([]uint64{inodeOf(info)}))
		})

		It("replaces the content of an existing file", func() {
			path := filepath.Join(dir, "import.bundle")
			Expect(os.WriteFile(path, []byte("a longer old content"), 0o644)).To(Succeed())

			_, err := receiveToFile(path, 0o644, chunks("new"))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.ReadFile(path)).To(Equal([]byte("new")))
		})

		It("refuses a symlink in place of the file and leaves its target alone", func() {
			path := filepath.Join(dir, "import.bundle")
			Expect(os.Symlink(filepath.Join(outside, "key"), path)).To(Succeed())

			_, err := receiveToFile(path, 0o644, chunks("overwritten"))
			Expect(err).To(MatchError(ContainSubstring("symlink")))
			Expect(os.ReadFile(filepath.Join(outside, "key"))).To(Equal([]byte("root only")))
		})

		It("refuses a dangling symlink instead of creating its target", func() {
			path := filepath.Join(dir, "import.bundle")
			Expect(os.Symlink(filepath.Join(outside, "new"), path)).To(Succeed())

			_, err := receiveToFile(path, 0o644, chunks("data"))
			Expect(err).To(MatchError(ContainSubstring("symlink")))
			Expect(filepath.Join(outside, "new")).NotTo(BeAnExistingFile())
		})

		It("refuses a symlinked directory above the file", func() {
			link := filepath.Join(dir, "work")
			Expect(os.Symlink(outside, link)).To(Succeed())

			_, err := receiveToFile(filepath.Join(link, "planted"), 0o644, chunks("data"))
			Expect(err).To(MatchError(ContainSubstring("symlink")))
			Expect(filepath.Join(outside, "planted")).NotTo(BeAnExistingFile())
		})

		It("refuses a hard link and leaves the file unchanged", func() {
			path := filepath.Join(dir, "import.bundle")
			Expect(os.Link(filepath.Join(outside, "key"), path)).To(Succeed())

			_, err := receiveToFile(path, 0o644, chunks("overwritten"))
			Expect(err).To(MatchError(ContainSubstring("links")))
			Expect(os.ReadFile(filepath.Join(outside, "key"))).To(Equal([]byte("root only")))
		})

		It("refuses a FIFO without waiting for a reader", func() {
			path := filepath.Join(dir, "import.bundle")
			Expect(syscall.Mkfifo(path, 0o644)).To(Succeed())

			done := make(chan error, 1)
			go func() {
				_, err := receiveToFile(path, 0o644, chunks("data"))
				done <- err
			}()
			Eventually(done, 5*time.Second).Should(Receive(MatchError(ContainSubstring("not a regular file"))))
		})

		It("changes the owner of the file it opened, also when the path changed during the transfer", func() {
			path := filepath.Join(dir, "import.bundle")
			moved := filepath.Join(dir, "moved.bundle")
			var owned []uint64
			chownStreamed = func(f *os.File) {
				info, err := f.Stat()
				Expect(err).NotTo(HaveOccurred())
				owned = append(owned, inodeOf(info))
			}

			swapped := false
			next := chunks("data")
			_, err := receiveToFile(path, 0o644, func() ([]byte, error) {
				if !swapped {
					swapped = true
					// What an agent can do while the file streams in: move
					// the file away and put a symlink in its place.
					Expect(os.Rename(path, moved)).To(Succeed())
					Expect(os.Symlink(filepath.Join(outside, "key"), path)).To(Succeed())
				}
				return next()
			})
			Expect(err).NotTo(HaveOccurred())

			info, err := os.Stat(moved)
			Expect(err).NotTo(HaveOccurred())
			keyInfo, err := os.Stat(filepath.Join(outside, "key"))
			Expect(err).NotTo(HaveOccurred())
			Expect(owned).To(Equal([]uint64{inodeOf(info)}))
			Expect(owned).NotTo(ContainElement(inodeOf(keyInfo)))
			Expect(os.ReadFile(moved)).To(Equal([]byte("data")))
			Expect(os.ReadFile(filepath.Join(outside, "key"))).To(Equal([]byte("root only")))
		})
	})
})
