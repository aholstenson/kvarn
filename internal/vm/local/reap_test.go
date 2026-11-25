package local_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/local"
	"github.com/aholstenson/kvarn/internal/vm/local/vmtable"
)

// fakeProc writes /proc/<pid>/comm and /proc/<pid>/cmdline under root, in
// the format of the Linux kernel.
func fakeProc(root string, pid int, comm string, args ...string) {
	dir := filepath.Join(root, strconv.Itoa(pid))
	ExpectWithOffset(1, os.MkdirAll(dir, 0o755)).To(Succeed())
	ExpectWithOffset(1, os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644)).To(Succeed())
	cmdline := strings.Join(args, "\x00") + "\x00"
	ExpectWithOffset(1, os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o644)).To(Succeed())
}

// fakeQEMU writes a /proc entry for a QEMU with guest CID cid.
func fakeQEMU(root string, pid int, cid uint32) {
	fakeProc(root, pid, "qemu-system-x86",
		"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid="+strconv.FormatUint(uint64(cid), 10))
}

var _ = Describe("orphan reaping", func() {
	var procRoot string

	BeforeEach(func() {
		procRoot = GinkgoT().TempDir()
	})

	entry := func(id string, pid int, cid uint32) vmtable.Entry {
		return vmtable.Entry{ID: id, PID: pid, CID: cid, Comm: "qemu-system-x86"}
	}

	Describe("OrphanVerdict", func() {
		It("stops a live QEMU with the recorded comm and CID", func() {
			fakeQEMU(procRoot, 100, 70000)
			stop, _ := local.OrphanVerdict(entry("vm", 100, 70000), procRoot)
			Expect(stop).To(BeTrue())
		})

		It("leaves a PID that has exited alone", func() {
			stop, reason := local.OrphanVerdict(entry("vm", 100, 70000), procRoot)
			Expect(stop).To(BeFalse())
			Expect(reason).To(ContainSubstring("exited"))
		})

		It("leaves a reused PID that another program has now alone", func() {
			fakeProc(procRoot, 100, "bash", "bash", "-c", "sleep 1")
			stop, reason := local.OrphanVerdict(entry("vm", 100, 70000), procRoot)
			Expect(stop).To(BeFalse())
			Expect(reason).To(ContainSubstring("another program"))
		})

		It("leaves a reused PID alone when the comm differs from the recorded one", func() {
			fakeProc(procRoot, 100, "qemu-system-aar",
				"qemu-system-aarch64", "-device", "vhost-vsock-pci,guest-cid=70000")
			stop, _ := local.OrphanVerdict(entry("vm", 100, 70000), procRoot)
			Expect(stop).To(BeFalse())
		})

		It("leaves a reused PID alone when another QEMU now has it", func() {
			// Another kvarn process started a QEMU that got the PID of the
			// dead one. Only the guest CID tells the two apart.
			fakeQEMU(procRoot, 100, 80000)
			stop, reason := local.OrphanVerdict(entry("vm", 100, 70000), procRoot)
			Expect(stop).To(BeFalse())
			Expect(reason).To(ContainSubstring("another VM"))
		})

		It("leaves a QEMU without a vsock device alone", func() {
			fakeProc(procRoot, 100, "qemu-system-x86", "qemu-system-x86_64", "-nographic")
			stop, _ := local.OrphanVerdict(entry("vm", 100, 70000), procRoot)
			Expect(stop).To(BeFalse())
		})

		It("stops a QEMU whose comm was not recorded when the CID matches", func() {
			fakeQEMU(procRoot, 100, 70000)
			e := entry("vm", 100, 70000)
			e.Comm = ""
			stop, _ := local.OrphanVerdict(e, procRoot)
			Expect(stop).To(BeTrue())
		})
	})

	Describe("ReapRunDir", func() {
		It("stops only the QEMU processes that are still the recorded ones", func() {
			dir := GinkgoT().TempDir()
			table, err := vmtable.Open(filepath.Join(dir, "vms.json"))
			Expect(err).NotTo(HaveOccurred())
			Expect(table.Add(entry("live", 100, 70000))).To(Succeed())
			Expect(table.Add(entry("gone", 101, 70001))).To(Succeed())
			Expect(table.Add(entry("reused", 102, 70002))).To(Succeed())
			fakeQEMU(procRoot, 100, 70000)
			fakeQEMU(procRoot, 102, 90000)

			var stopped []int
			local.ReapRunDir(dir, procRoot, func(pid int) { stopped = append(stopped, pid) })

			Expect(stopped).To(Equal([]int{100}))
		})

		It("does nothing for a run directory without a VM table", func() {
			local.ReapRunDir(GinkgoT().TempDir(), procRoot, func(int) { Fail("stopped a process") })
		})
	})

	Describe("ReapLegacyTable", func() {
		var tmp, tablePath string

		BeforeEach(func() {
			tmp = GinkgoT().TempDir()
			tablePath = filepath.Join(GinkgoT().TempDir(), "kvarn", "vms.json")
		})

		write := func(name string) string {
			path := filepath.Join(tmp, name)
			Expect(os.WriteFile(path, []byte("x"), 0o600)).To(Succeed())
			return path
		}

		It("stops the QEMU of each entry, removes its files and then the table", func() {
			disk := write("kvarn-disk-1.qcow2")
			seed := write("kvarn-disk-1.qcow2.cidata.iso")
			vars := write("kvarn-ovmf-vars-1.fd")
			qmp := write("kvarn-disk-1.qcow2.qmp")
			table, err := vmtable.Open(tablePath)
			Expect(err).NotTo(HaveOccurred())
			e := entry("old", 100, 5)
			e.TmpDisk, e.TmpSeed, e.TmpVars, e.QMPSock = disk, seed, vars, qmp
			Expect(table.Add(e)).To(Succeed())
			fakeQEMU(procRoot, 100, 5)

			var stopped []int
			local.ReapLegacyTable(tablePath, procRoot, func(pid int) { stopped = append(stopped, pid) })

			Expect(stopped).To(Equal([]int{100}))
			for _, p := range []string{disk, seed, vars, qmp, tablePath} {
				_, err := os.Stat(p)
				Expect(os.IsNotExist(err)).To(BeTrue(), "expected %s to be removed", p)
			}
		})

		It("does not signal a PID that a process of another program now has", func() {
			table, err := vmtable.Open(tablePath)
			Expect(err).NotTo(HaveOccurred())
			Expect(table.Add(entry("old", 100, 5))).To(Succeed())
			fakeProc(procRoot, 100, "postgres", "postgres")

			local.ReapLegacyTable(tablePath, procRoot, func(int) { Fail("stopped a process") })

			_, err = os.Stat(tablePath)
			Expect(os.IsNotExist(err)).To(BeTrue())
		})

		It("does nothing when there is no legacy table", func() {
			local.ReapLegacyTable(tablePath, procRoot, func(int) { Fail("stopped a process") })
		})
	})
})

var _ = Describe("ReadCIDFromCmdline", func() {
	var dir string

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
	})

	writeCmdline := func(args ...string) string {
		path := filepath.Join(dir, "cmdline")
		content := strings.Join(args, "\x00") + "\x00"
		ExpectWithOffset(1, os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
		return path
	}

	It("returns 0 when the file does not exist", func() {
		Expect(local.ReadCIDFromCmdline(filepath.Join(dir, "missing"))).To(BeZero())
	})

	It("returns 0 for a process without a vsock device argument", func() {
		path := writeCmdline("bash", "-c", "sleep 100")
		Expect(local.ReadCIDFromCmdline(path)).To(BeZero())
	})

	It("extracts the guest-cid from a vhost-vsock-pci device argument", func() {
		path := writeCmdline("qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=8")
		Expect(local.ReadCIDFromCmdline(path)).To(Equal(uint32(8)))
	})

	It("returns 0 when the vhost-vsock-pci argument has no guest-cid field", func() {
		path := writeCmdline("qemu-system-x86_64", "-device", "vhost-vsock-pci,id=vsock0")
		Expect(local.ReadCIDFromCmdline(path)).To(BeZero())
	})

	It("ignores non-vhost-vsock-pci device arguments", func() {
		path := writeCmdline("qemu-system-x86_64",
			"-device", "virtio-net-pci,netdev=net0",
			"-device", "vhost-vsock-pci,guest-cid=12")
		Expect(local.ReadCIDFromCmdline(path)).To(Equal(uint32(12)))
	})
})

var _ = Describe("CheckSocketPath", func() {
	It("accepts a path that fits in a unix socket address", func() {
		Expect(local.CheckSocketPath("/tmp/kvarn-run-1-ab/vm1.qmp")).To(Succeed())
	})

	It("refuses a longer path and names TMPDIR as the fix", func() {
		path := "/" + strings.Repeat("d", 100) + "/vm1.qmp"
		Expect(local.CheckSocketPath(path)).To(MatchError(ContainSubstring("TMPDIR")))
	})
})
