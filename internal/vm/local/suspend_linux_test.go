//go:build linux

package local_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/local"
)

// These specs boot real QEMU VMs. They run only when KVARN_VM_IMAGE names a
// base image. The host needs KVM, /dev/vhost-vsock, qemu-system-x86_64 and
// OVMF, and the test binary must carry the runner:
//
//	go test -c -tags embedrunner -o local.test ./internal/vm/local
//	KVARN_VM_IMAGE=$PWD/dist/amd64/disk.qcow2 ./local.test -ginkgo.v
//
// KVARN_VM_EXPECT_REDIAL=1 also waits for the runner to dial the new
// listener after a resume, which needs a runner that reconnects.
var _ = Describe("linux suspend and resume", Ordered, func() {
	var (
		provider *local.Provider
		image    string
		ctx      context.Context
	)

	BeforeAll(func() {
		image = os.Getenv("KVARN_VM_IMAGE")
		if image == "" {
			Skip("KVARN_VM_IMAGE is not set")
		}
		// The zero value, not NewProvider: the startup sweep and the orphan
		// reaper would act on VMs that another process on this host runs.
		provider = &local.Provider{}
		ctx = context.Background()
	})

	// acceptRunner waits for the runner to dial the listener and returns
	// the first bytes it sends.
	acceptRunner := func(ln net.Listener, timeout time.Duration) (net.Conn, string, error) {
		type result struct {
			conn net.Conn
			err  error
		}
		ch := make(chan result, 1)
		go func() {
			c, err := ln.Accept()
			ch <- result{c, err}
		}()
		select {
		case r := <-ch:
			if r.err != nil {
				return nil, "", r.err
			}
			buf := make([]byte, 24)
			_ = r.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			n, _ := io.ReadFull(r.conn, buf)
			return r.conn, string(buf[:n]), nil
		case <-time.After(timeout):
			return nil, "", errors.New("no runner connection")
		}
	}

	// guestAnswers dials the guest's SSH port over the host netstack. A
	// connection, or a refusal, proves the guest kernel and its NIC run.
	guestAnswers := func(v *vm.VM, timeout time.Duration) error {
		dctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		c, err := v.DialGuest(dctx, 22)
		if err != nil {
			if strings.Contains(err.Error(), "refused") {
				return nil
			}
			return err
		}
		return c.Close()
	}

	allocated := func(path string) string {
		out, err := exec.Command("du", "-sh", path).Output()
		Expect(err).NotTo(HaveOccurred())
		return strings.Fields(string(out))[0]
	}

	It("suspends a VM to disk and resumes it with the guest alive", func() {
		if runtime.GOARCH != "amd64" {
			Skip("the QEMU provider runs x86_64 guests only")
		}

		created, rc, err := provider.Create(ctx, vm.CreateOpts{
			Image: &vm.ProviderImage{Base: &vm.BaseImage{DiskImagePath: image}},
			Token: "suspend-test",
		})
		Expect(err).NotTo(HaveOccurred())
		destroyed := false
		DeferCleanup(func() {
			if !destroyed {
				_ = provider.Destroy(ctx, created.ID)
			}
		})

		conn, first, err := acceptRunner(rc.Listener, 3*time.Minute)
		Expect(err).NotTo(HaveOccurred())
		Expect(first).To(HavePrefix("POST /kvarn.v1.Bridge"))
		Expect(guestAnswers(created, 10*time.Second)).To(Succeed())

		By("pausing and unpausing")
		Expect(provider.Pause(ctx, created.ID)).To(Succeed())
		Expect(provider.Pause(ctx, created.ID)).To(Succeed(), "pausing twice is not an error")
		Expect(guestAnswers(created, 2*time.Second)).NotTo(Succeed(), "a paused guest does not answer")
		Expect(provider.Unpause(ctx, created.ID)).To(Succeed())
		Expect(guestAnswers(created, 10*time.Second)).To(Succeed())

		By("suspending")
		dir := filepath.Join(GinkgoT().TempDir(), "snapshot")
		start := time.Now()
		Expect(provider.Suspend(ctx, created.ID, dir)).To(Succeed())
		suspendTime := time.Since(start)
		conn.Close()
		rc.Listener.Close()

		vms, err := provider.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(vms).To(BeEmpty())

		for _, name := range []string{"manifest.json", "state.qemu", "disk.qcow2", "seed.iso", "nvram", "ca.crt", "ca.key"} {
			Expect(filepath.Join(dir, name)).To(BeAnExistingFile())
		}
		keyInfo, err := os.Stat(filepath.Join(dir, "ca.key"))
		Expect(err).NotTo(HaveOccurred())
		Expect(keyInfo.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		stateInfo, err := os.Stat(filepath.Join(dir, "state.qemu"))
		Expect(err).NotTo(HaveOccurred())

		AddReportEntry("suspend time", suspendTime.String())
		AddReportEntry("state file bytes", stateInfo.Size())
		AddReportEntry("state file on disk", allocated(filepath.Join(dir, "state.qemu")))
		AddReportEntry("disk on disk", allocated(filepath.Join(dir, "disk.qcow2")))
		AddReportEntry("snapshot on disk", allocated(dir))

		By("resuming")
		start = time.Now()
		resumed, rc2, err := provider.Resume(ctx, dir, vm.ResumeOpts{})
		Expect(err).NotTo(HaveOccurred())
		resumeTime := time.Since(start)
		AddReportEntry("resume time", resumeTime.String())
		DeferCleanup(func() { _ = provider.Destroy(ctx, resumed.ID) })
		destroyed = true

		Expect(rc2.ExpectedPeerCID).To(Equal(rc.ExpectedPeerCID), "the guest keeps its vsock CID")
		Expect(resumed.ID).To(Equal(created.ID))
		Expect(resumed.Token).To(Equal(created.Token))
		Expect(resumed.ProxyCAPEM).To(Equal(created.ProxyCAPEM))
		Expect(rc2.Listener).NotTo(BeNil())
		Expect(dir).NotTo(BeADirectory(), "a resumed snapshot is removed")

		Eventually(func() error { return guestAnswers(resumed, 5*time.Second) }).
			WithTimeout(30 * time.Second).Should(Succeed())
		AddReportEntry("guest answers after", time.Since(start).String())

		if os.Getenv("KVARN_VM_EXPECT_REDIAL") != "" {
			c, first, err := acceptRunner(rc2.Listener, time.Minute)
			Expect(err).NotTo(HaveOccurred())
			Expect(first).To(HavePrefix("POST /kvarn.v1.Bridge"))
			AddReportEntry("runner dialed again after", time.Since(start).String())
			c.Close()
		}

		By("destroying the resumed VM")
		Expect(provider.Destroy(ctx, resumed.ID)).To(Succeed())
	})

	// KVARN_VM_SNAPSHOT_DIR splits a suspend and its resume over two runs
	// of the test binary, which is what an orchestrator restart does: run
	// once with KVARN_VM_SNAPSHOT_PHASE=suspend, then again with =resume.
	It("resumes a snapshot that another process made", func() {
		dir := os.Getenv("KVARN_VM_SNAPSHOT_DIR")
		phase := os.Getenv("KVARN_VM_SNAPSHOT_PHASE")
		if dir == "" || phase == "" {
			Skip("KVARN_VM_SNAPSHOT_DIR and KVARN_VM_SNAPSHOT_PHASE are not set")
		}
		switch phase {
		case "suspend":
			created, rc, err := provider.Create(ctx, vm.CreateOpts{
				Image: &vm.ProviderImage{Base: &vm.BaseImage{DiskImagePath: image}},
				Token: "restart-test",
			})
			Expect(err).NotTo(HaveOccurred())
			conn, _, err := acceptRunner(rc.Listener, 3*time.Minute)
			Expect(err).NotTo(HaveOccurred())
			Expect(provider.Suspend(ctx, created.ID, dir)).To(Succeed())
			conn.Close()
			rc.Listener.Close()
		case "resume":
			resumed, _, err := provider.Resume(ctx, dir, vm.ResumeOpts{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = provider.Destroy(ctx, resumed.ID) })
			Expect(resumed.Token).To(Equal("restart-test"))
			Eventually(func() error { return guestAnswers(resumed, 5*time.Second) }).
				WithTimeout(30 * time.Second).Should(Succeed())
		default:
			Fail("unknown KVARN_VM_SNAPSHOT_PHASE " + phase)
		}
	})

	It("refuses to resume a directory without a snapshot", func() {
		_, _, err := provider.Resume(ctx, GinkgoT().TempDir(), vm.ResumeOpts{})
		Expect(err).To(MatchError(ContainSubstring("manifest")))
	})

	It("reports an unknown VM", func() {
		err := provider.Suspend(ctx, "local-missing", filepath.Join(GinkgoT().TempDir(), "snap"))
		Expect(err).To(MatchError(ContainSubstring("not found")))
		Expect(errors.Is(err, vm.ErrDestroyedDuringSuspend)).To(BeFalse())
	})
})
