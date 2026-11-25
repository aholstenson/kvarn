//go:build linux

package local_test

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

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
