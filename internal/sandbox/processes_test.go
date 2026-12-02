package sandbox_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/aholstenson/kvarn/internal/sandbox"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The process scripts act on every process of the current user, which on a
// developer machine is the whole login. These tests put a fake ps first on
// PATH that lists only processes the test started itself, so the real kill
// can only reach those.
var _ = Describe("Leftover processes", func() {
	var (
		runner  *hostExecRunner
		pidFile string
		started []*exec.Cmd
	)

	// startIn starts a process in the process group pgid, or in a group of
	// its own when pgid is 0.
	startIn := func(pgid int) *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
		Expect(cmd.Start()).To(Succeed())
		started = append(started, cmd)
		return cmd
	}
	start := func() *exec.Cmd { return startIn(0) }
	pid := func(cmd *exec.Cmd) string { return strconv.Itoa(cmd.Process.Pid) }
	// list makes the fake ps report cmds: their IDs, or their IDs and
	// process groups when it is asked for both.
	list := func(cmds ...*exec.Cmd) {
		lines := make([]string, 0, len(cmds))
		for _, c := range cmds {
			pgid, err := syscall.Getpgid(c.Process.Pid)
			Expect(err).NotTo(HaveOccurred())
			lines = append(lines, pid(c)+" "+strconv.Itoa(pgid))
		}
		Expect(os.WriteFile(pidFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644)).To(Succeed())
	}

	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		pidFile = filepath.Join(dir, "pids")
		fakePS := "#!/bin/sh\ncase \"$*\" in *pgid*) cat \"$PIDFILE\" ;; *) awk '{print $1}' \"$PIDFILE\" ;; esac\n"
		Expect(os.WriteFile(filepath.Join(dir, "ps"), []byte(fakePS), 0o755)).To(Succeed())
		runner = &hostExecRunner{
			mockRunnerProxy: newMockRunner(),
			env:             []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "PIDFILE=" + pidFile},
		}
		started = nil
	})

	AfterEach(func() {
		for _, cmd := range started {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	It("lists the processes ps reports", func() {
		before := start()
		list(before)
		pids, err := sandbox.UserProcesses(context.Background(), runner)
		Expect(err).NotTo(HaveOccurred())
		Expect(pids).To(Equal([]string{pid(before)}))
	})

	It("kills the processes that started after the listing and keeps the rest", func() {
		before := start()
		after := start()
		list(before, after)

		killed, err := sandbox.KillProcessesExcept(context.Background(), runner, []string{pid(before)})
		Expect(err).NotTo(HaveOccurred())
		Expect(killed).To(Equal(1))

		Expect(after.Wait()).To(MatchError(ContainSubstring("killed")))
		Expect(before.ProcessState).To(BeNil(), "the kept process is still running")
	})

	It("keeps a process that started later in the group of a kept process", func() {
		server := start()
		worker := startIn(server.Process.Pid)
		stray := start()
		list(server, worker, stray)

		killed, err := sandbox.KillProcessesExcept(context.Background(), runner, []string{pid(server)})
		Expect(err).NotTo(HaveOccurred())
		Expect(killed).To(Equal(1))

		Expect(stray.Wait()).To(MatchError(ContainSubstring("killed")))
		Expect(worker.ProcessState).To(BeNil(), "the server's worker is still running")
		Expect(server.ProcessState).To(BeNil(), "the kept process is still running")
	})
})
