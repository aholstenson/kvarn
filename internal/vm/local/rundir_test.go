//go:build darwin || linux

package local_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

var _ = Describe("run directory", func() {
	var tmp string

	exists := func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	}

	BeforeEach(func() {
		tmp = GinkgoT().TempDir()
	})

	Describe("CreateRunDir", func() {
		It("makes a private directory named after this process", func() {
			d, err := local.CreateRunDir(tmp)
			Expect(err).NotTo(HaveOccurred())

			Expect(filepath.Dir(d.Path())).To(Equal(tmp))
			Expect(filepath.Base(d.Path())).To(HavePrefix("kvarn-run-" + strconv.Itoa(os.Getpid()) + "-"))
			info, err := os.Stat(d.Path())
			Expect(err).NotTo(HaveOccurred())
			Expect(info.IsDir()).To(BeTrue())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o700)))
		})

		It("holds the lock on the directory", func() {
			d, err := local.CreateRunDir(tmp)
			Expect(err).NotTo(HaveOccurred())

			_, err = local.LockDir(d.Path())
			Expect(errors.Is(err, unix.EWOULDBLOCK)).To(BeTrue(), "expected the lock to be held, got %v", err)
		})

		It("leaves no staging directory behind", func() {
			_, err := local.CreateRunDir(tmp)
			Expect(err).NotTo(HaveOccurred())

			entries, err := os.ReadDir(tmp)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(HaveLen(1))
		})

		It("gives each VM a short base name of its own", func() {
			d, err := local.CreateRunDir(tmp)
			Expect(err).NotTo(HaveOccurred())

			a, b := d.NewVMBase(), d.NewVMBase()
			Expect(a).NotTo(Equal(b))
			Expect(filepath.Dir(a)).To(Equal(d.Path()))
			Expect(len(filepath.Base(a))).To(BeNumerically("<", 8))
		})

		It("keeps the QMP socket path of a VM within the unix socket limit under /tmp", func() {
			// /tmp is the usual temp directory on Linux. A long PID and the
			// random part must still leave room for the socket name.
			path := "/tmp/kvarn-run-4194304-0123456789abcdef/vm123456.qmp"
			Expect(local.CheckSocketPath(path)).To(Succeed())
		})
	})

	Describe("SweepRunDirs", func() {
		mkRunDir := func(name string) string {
			path := filepath.Join(tmp, name)
			Expect(os.Mkdir(path, 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(path, "vm1.qcow2"), []byte("x"), 0o600)).To(Succeed())
			return path
		}

		It("leaves a run directory alone while its owner holds the lock", func() {
			path := mkRunDir("kvarn-run-1-aa")
			lock, err := local.LockDir(path)
			Expect(err).NotTo(HaveOccurred())
			defer lock.Close()

			var reaped []string
			local.SweepRunDirs(tmp, time.Now(), func(dir string) { reaped = append(reaped, dir) })

			Expect(exists(filepath.Join(path, "vm1.qcow2"))).To(BeTrue())
			Expect(reaped).To(BeEmpty())
		})

		It("reaps and removes a run directory whose owner has exited", func() {
			path := mkRunDir("kvarn-run-1-bb")

			var reaped []string
			local.SweepRunDirs(tmp, time.Now(), func(dir string) {
				// The files are still there when reap runs, so it can read
				// the VM table.
				Expect(exists(filepath.Join(dir, "vm1.qcow2"))).To(BeTrue())
				reaped = append(reaped, dir)
			})

			Expect(reaped).To(Equal([]string{path}))
			Expect(exists(path)).To(BeFalse())
		})

		It("removes a run directory once its owner releases the lock", func() {
			path := mkRunDir("kvarn-run-1-cc")
			lock, err := local.LockDir(path)
			Expect(err).NotTo(HaveOccurred())
			local.SweepRunDirs(tmp, time.Now(), nil)
			Expect(exists(path)).To(BeTrue())

			// The kernel releases the lock this way when the owner exits.
			Expect(lock.Close()).To(Succeed())
			local.SweepRunDirs(tmp, time.Now(), nil)
			Expect(exists(path)).To(BeFalse())
		})

		It("leaves the run directory of a live Provider alone", func() {
			d, err := local.CreateRunDir(tmp)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(d.NewVMBase()+".qcow2", []byte("x"), 0o600)).To(Succeed())

			local.SweepRunDirs(tmp, time.Now(), func(string) { Fail("reaped a live run directory") })

			Expect(exists(d.Path())).To(BeTrue())
		})

		It("leaves a new staging directory alone and removes an old unlocked one", func() {
			fresh := filepath.Join(tmp, "kvarn-new-1")
			old := filepath.Join(tmp, "kvarn-new-2")
			Expect(os.Mkdir(fresh, 0o700)).To(Succeed())
			Expect(os.Mkdir(old, 0o700)).To(Succeed())
			past := time.Now().Add(-time.Hour)
			Expect(os.Chtimes(old, past, past)).To(Succeed())

			local.SweepRunDirs(tmp, time.Now(), func(string) { Fail("reaped a staging directory") })

			Expect(exists(fresh)).To(BeTrue())
			Expect(exists(old)).To(BeFalse())
		})

		It("leaves other entries of the temp directory alone", func() {
			other := mkRunDir("some-other-dir")
			file := filepath.Join(tmp, "kvarn-run-file")
			Expect(os.WriteFile(file, []byte("x"), 0o600)).To(Succeed())
			target := mkRunDir("target")
			link := filepath.Join(tmp, "kvarn-run-link")
			Expect(os.Symlink(target, link)).To(Succeed())

			local.SweepRunDirs(tmp, time.Now(), nil)

			for _, p := range []string{other, file, link, filepath.Join(target, "vm1.qcow2")} {
				Expect(exists(p)).To(BeTrue(), "expected %s to survive", p)
			}
		})
	})

	Describe("a zero Provider", func() {
		It("makes its run directory on first use and keeps it", func() {
			p := &local.Provider{}
			a, err := local.RunDirOf(p)
			Expect(err).NotTo(HaveOccurred())
			b, err := local.RunDirOf(p)
			Expect(err).NotTo(HaveOccurred())
			Expect(a).To(Equal(b))
			Expect(strings.HasPrefix(filepath.Base(a), "kvarn-run-")).To(BeTrue())
			DeferCleanup(os.RemoveAll, a)
		})
	})
})
