//go:build linux

package local_test

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

// makeProc writes a fake /proc/<pid>/cmdline entry under procRoot using NUL
// byte separators, mirroring the Linux kernel format.
func makeProc(procRoot, pid string, args ...string) {
	dir := filepath.Join(procRoot, pid)
	ExpectWithOffset(1, os.MkdirAll(dir, 0o755)).To(Succeed())
	cmdline := strings.Join(args, "\x00") + "\x00"
	ExpectWithOffset(1, os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o644)).To(Succeed())
}

// makeProcWithComm writes a fake /proc/<pid> directory with both a cmdline
// and a comm file, since walkQEMUProcs now consults comm alongside cmdline.
func makeProcWithComm(procRoot, pid, comm string, args ...string) {
	makeProc(procRoot, pid, args...)
	dir := filepath.Join(procRoot, pid)
	ExpectWithOffset(1, os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644)).To(Succeed())
}

var _ = Describe("scanHighestQEMUCIDFromProc", func() {
	var procRoot string

	BeforeEach(func() {
		procRoot = GinkgoT().TempDir()
	})

	It("returns 0 when the proc directory is empty", func() {
		Expect(local.ScanHighestQEMUCIDFromProc(procRoot)).To(BeZero())
	})

	It("returns 0 when the proc directory does not exist", func() {
		Expect(local.ScanHighestQEMUCIDFromProc(filepath.Join(procRoot, "nonexistent"))).To(BeZero())
	})

	It("ignores non-numeric proc entries such as 'self'", func() {
		dir := filepath.Join(procRoot, "self")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "cmdline"),
			[]byte("qemu-system-x86_64\x00-device\x00vhost-vsock-pci,guest-cid=10\x00"), 0o644)).To(Succeed())
		Expect(local.ScanHighestQEMUCIDFromProc(procRoot)).To(BeZero())
	})

	It("returns the CID from a single QEMU process", func() {
		makeProc(procRoot, "1234",
			"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=5")
		Expect(local.ScanHighestQEMUCIDFromProc(procRoot)).To(Equal(uint32(5)))
	})

	It("returns the highest CID across multiple QEMU processes", func() {
		makeProc(procRoot, "100",
			"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=3")
		makeProc(procRoot, "101",
			"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=7")
		makeProc(procRoot, "102",
			"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=5")
		Expect(local.ScanHighestQEMUCIDFromProc(procRoot)).To(Equal(uint32(7)))
	})

	It("returns 0 when no process has a vsock device", func() {
		makeProc(procRoot, "200", "bash", "-c", "sleep 100")
		Expect(local.ScanHighestQEMUCIDFromProc(procRoot)).To(BeZero())
	})

	It("ignores processes without a vsock device and returns the highest among those that do", func() {
		makeProc(procRoot, "200", "bash", "-c", "sleep 100")
		makeProc(procRoot, "201",
			"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=4")
		Expect(local.ScanHighestQEMUCIDFromProc(procRoot)).To(Equal(uint32(4)))
	})

	It("tolerates a PID directory with no cmdline file", func() {
		Expect(os.MkdirAll(filepath.Join(procRoot, "999"), 0o755)).To(Succeed())
		Expect(local.ScanHighestQEMUCIDFromProc(procRoot)).To(BeZero())
	})
})

var _ = Describe("NewProvider CID seeding", func() {
	It("allocates CID 3 on first call when no VMs are running", func() {
		// highest=0 means no running VMs; seeding is skipped and nextCID stays 0.
		p := local.NewProviderWithHighestCID(0)
		Expect(p.AllocateCIDForTest()).To(Equal(uint32(3)))
	})

	It("allocates highest+1 on first call when VMs are already running", func() {
		// Simulate orphaned VMs holding CIDs 3-10; next allocation must be 11.
		p := local.NewProviderWithHighestCID(10)
		Expect(p.AllocateCIDForTest()).To(Equal(uint32(11)))
	})

	It("allocates sequentially after the initial seeded value", func() {
		p := local.NewProviderWithHighestCID(5)
		Expect(p.AllocateCIDForTest()).To(Equal(uint32(6)))
		Expect(p.AllocateCIDForTest()).To(Equal(uint32(7)))
		Expect(p.AllocateCIDForTest()).To(Equal(uint32(8)))
	})

	It("seeds correctly from a proc scan that finds running VMs", func() {
		procRoot := GinkgoT().TempDir()
		makeProc(procRoot, "42",
			"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=10")

		highest := local.ScanHighestQEMUCIDFromProc(procRoot)
		Expect(highest).To(Equal(uint32(10)))

		p := local.NewProviderWithHighestCID(highest)
		Expect(p.AllocateCIDForTest()).To(Equal(uint32(11)))
	})
})

var _ = Describe("WalkQEMUProcs", func() {
	var procRoot string

	BeforeEach(func() {
		procRoot = GinkgoT().TempDir()
	})

	It("returns the pid, cid, and comm for matching processes", func() {
		makeProcWithComm(procRoot, "100", "qemu-system-x86",
			"qemu-system-x86_64", "-device", "vhost-vsock-pci,guest-cid=7")

		entries := local.WalkQEMUProcs(procRoot)
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].PID).To(Equal(100))
		Expect(entries[0].CID).To(Equal(uint32(7)))
		Expect(entries[0].Comm).To(Equal("qemu-system-x86"))
	})

	It("skips non-QEMU processes that don't expose a vsock device", func() {
		makeProcWithComm(procRoot, "200", "bash", "bash", "-c", "sleep 1")
		Expect(local.WalkQEMUProcs(procRoot)).To(BeEmpty())
	})

	It("keeps a QEMU process even when it has no guest-cid (comm match)", func() {
		makeProcWithComm(procRoot, "300", "qemu-system-x86",
			"qemu-system-x86_64", "-nographic")
		entries := local.WalkQEMUProcs(procRoot)
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].CID).To(BeZero())
	})
})

// deathSignalHelperEnv makes the test binary act as a process that starts a
// child through StartWithDeathSignal, prints the PID of the child and waits.
const deathSignalHelperEnv = "KVARN_TEST_DEATH_SIGNAL_HELPER"

func init() {
	if os.Getenv(deathSignalHelperEnv) != "1" {
		return
	}
	// The start comes from a goroutine that is locked to its thread and
	// then returns, which makes the runtime end that thread. The child
	// must live through that: only the end of the process may kill it.
	pids := make(chan int)
	go func() {
		runtime.LockOSThread()
		cmd := exec.Command("sleep", "300")
		if err := local.StartWithDeathSignal(cmd); err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		pids <- cmd.Process.Pid
	}()
	pid := <-pids
	time.Sleep(200 * time.Millisecond)
	fmt.Println(pid)
	time.Sleep(time.Hour)
	os.Exit(0)
}

// processRuns reports whether pid exists and is not a zombie. A child whose
// parent died is a zombie until its new parent reaps it, and in a container
// the new parent can be a process that never does.
func processRuns(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state follows the command name, which is in parentheses.
	fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	return len(fields) > 0 && fields[0] != "Z"
}

var _ = Describe("StartWithDeathSignal", func() {
	It("forks every child from the same OS thread", func() {
		var tids []int
		for i := 0; i < 3; i++ {
			cmd := exec.Command("true")
			Expect(local.StartWithDeathSignal(cmd)).To(Succeed())
			Expect(cmd.Wait()).To(Succeed())
			// The parent-death signal cannot be read back, but the thread
			// that forked is the parent the kernel records for it.
			tids = append(tids, local.LockedThreadTID())
		}
		Expect(tids[0]).NotTo(BeZero())
		Expect(tids).To(HaveEach(tids[0]))
	})

	It("kills a child when the process that started it exits", func() {
		helper := exec.Command(os.Args[0])
		helper.Env = append(os.Environ(), deathSignalHelperEnv+"=1")
		out, err := helper.StdoutPipe()
		Expect(err).NotTo(HaveOccurred())
		Expect(helper.Start()).To(Succeed())
		DeferCleanup(func() {
			_ = helper.Process.Kill()
			_ = helper.Wait()
		})

		line, err := bufio.NewReader(out).ReadString('\n')
		Expect(err).NotTo(HaveOccurred())
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		Expect(err).NotTo(HaveOccurred(), "helper said %q", line)
		DeferCleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

		By("keeping the child alive after the thread of the caller ends")
		Consistently(func() bool { return processRuns(pid) }, 300*time.Millisecond, 50*time.Millisecond).Should(BeTrue())

		By("killing the child when the helper process dies")
		Expect(helper.Process.Kill()).To(Succeed())
		_ = helper.Wait()
		Eventually(func() bool { return processRuns(pid) }, 5*time.Second, 50*time.Millisecond).Should(BeFalse())
	})
})
