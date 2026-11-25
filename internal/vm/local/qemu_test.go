package local_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/local"
)

var _ = Describe("QEMU snapshot logic", func() {
	Describe("ParseQEMUVersion", func() {
		It("reads a Debian version line", func() {
			v, err := local.ParseQEMUVersion("QEMU emulator version 8.2.2 (Debian 1:8.2.2+ds-0ubuntu1)\nCopyright (c) 2003-2023 Fabrice Bellard\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(v).To(Equal(local.QEMUVersion{Major: 8, Minor: 2, Micro: 2}))
		})

		It("reads a version without a micro number", func() {
			v, err := local.ParseQEMUVersion("QEMU emulator version 9.1")
			Expect(err).NotTo(HaveOccurred())
			Expect(v).To(Equal(local.QEMUVersion{Major: 9, Minor: 1}))
		})

		It("refuses output without a version", func() {
			_, err := local.ParseQEMUVersion("command not found")
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("MigrationURIs", func() {
		It("uses the file transport from QEMU 8.2", func() {
			out, in := local.MigrationURIs(local.QEMUVersion{Major: 8, Minor: 2}, "/snap/state.qemu")
			Expect(out).To(Equal("file:/snap/state.qemu"))
			Expect(in).To(Equal("file:/snap/state.qemu"))

			out, _ = local.MigrationURIs(local.QEMUVersion{Major: 10}, "/snap/state.qemu")
			Expect(out).To(Equal("file:/snap/state.qemu"))
		})

		It("pipes through cat before QEMU 8.2", func() {
			out, in := local.MigrationURIs(local.QEMUVersion{Major: 8, Minor: 1, Micro: 5}, "/snap/state.qemu")
			Expect(out).To(Equal("exec:cat > '/snap/state.qemu'"))
			Expect(in).To(Equal("exec:cat '/snap/state.qemu'"))
		})

		It("pipes through cat for a path that QEMU splits at a comma", func() {
			out, _ := local.MigrationURIs(local.QEMUVersion{Major: 9}, "/snap/a,b/state.qemu")
			Expect(out).To(Equal("exec:cat > '/snap/a,b/state.qemu'"))
		})

		It("quotes a single quote for the shell", func() {
			out, _ := local.MigrationURIs(local.QEMUVersion{Major: 7, Minor: 2}, "/snap/it's/state.qemu")
			Expect(out).To(Equal(`exec:cat > '/snap/it'\''s/state.qemu'`))
		})
	})

	Describe("QEMUArgs", func() {
		launch := func(incoming bool) local.QEMULaunch {
			return local.QEMULaunch{
				Spec: local.MachineSpec{
					CPUs:        4,
					MemoryBytes: 8 << 30,
					MAC:         "02:11:22:33:44:55",
					VsockPort:   1025,
					QEMU: &local.QEMUSpec{
						GuestCID:     7,
						FirmwareCode: "/usr/share/OVMF/OVMF_CODE.fd",
					},
				},
				MachineType: "pc-q35-8.2",
				Disk:        "/tmp/kvarn-disk-1.qcow2",
				Seed:        "/tmp/kvarn-disk-1.qcow2.cidata.iso",
				Vars:        "/tmp/a,b/vars.fd",
				QMPSock:     "/tmp/kvarn-disk-1.qcow2.qmp",
				Incoming:    incoming,
			}
		}

		// after returns the argument that follows flag with the given prefix.
		after := func(args []string, flag, prefix string) string {
			for i := 0; i+1 < len(args); i++ {
				if args[i] == flag && strings.HasPrefix(args[i+1], prefix) {
					return args[i+1]
				}
			}
			return ""
		}

		It("builds the machine from the spec", func() {
			args := local.QEMUArgs(launch(false))
			Expect(after(args, "-machine", "")).To(Equal("pc-q35-8.2"))
			Expect(after(args, "-smp", "")).To(Equal("4"))
			Expect(after(args, "-m", "")).To(Equal("8192"))
			Expect(after(args, "-device", "vhost-vsock-pci,")).To(Equal("vhost-vsock-pci,guest-cid=7"))
			Expect(after(args, "-device", "virtio-net-pci,")).To(Equal("virtio-net-pci,netdev=net0,mac=02:11:22:33:44:55"))
			Expect(after(args, "-drive", "if=pflash,format=raw,unit=0")).To(HaveSuffix("file=/usr/share/OVMF/OVMF_CODE.fd"))
			Expect(args).NotTo(ContainElement("-incoming"))
			Expect(args).NotTo(ContainElement("-S"))
		})

		It("doubles a comma in a file path", func() {
			args := local.QEMUArgs(launch(false))
			Expect(after(args, "-drive", "if=pflash,format=raw,unit=1")).To(HaveSuffix("file=/tmp/a,,b/vars.fd"))
		})

		It("waits paused for a deferred migration on resume", func() {
			plain := local.QEMUArgs(launch(false))
			args := local.QEMUArgs(launch(true))
			Expect(args[len(args)-3:]).To(Equal([]string{"-S", "-incoming", "defer"}))
			Expect(slices.Equal(args[:len(args)-3], plain)).To(BeTrue(), "a resume must use the same devices in the same order")
		})
	})

	Describe("ResolveMachineType", func() {
		machines := []local.QEMUMachine{{Name: "pc-q35-9.0", Alias: "q35"}, {Name: "pc-q35-8.2"}}

		It("resolves an alias", func() {
			Expect(local.ResolveMachineType(machines, "q35")).To(Equal("pc-q35-9.0"))
		})

		It("accepts a versioned name", func() {
			Expect(local.ResolveMachineType(machines, "pc-q35-8.2")).To(Equal("pc-q35-8.2"))
		})

		It("refuses an unknown name", func() {
			_, err := local.ResolveMachineType(machines, "virt")
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("CheckQEMUSnapshot", func() {
		var (
			spec    local.MachineSpec
			current local.QEMUVersion
		)

		BeforeEach(func() {
			dir := GinkgoT().TempDir()
			fw := filepath.Join(dir, "OVMF_CODE.fd")
			base := filepath.Join(dir, "disk.qcow2")
			Expect(os.WriteFile(fw, make([]byte, 4096), 0o600)).To(Succeed())
			Expect(os.WriteFile(base, make([]byte, 8192), 0o600)).To(Succeed())
			baseInfo, err := os.Stat(base)
			Expect(err).NotTo(HaveOccurred())

			current = local.QEMUVersion{Major: 8, Minor: 2, Micro: 2}
			spec = local.MachineSpec{
				CPUs: 2, MemoryBytes: 4 << 30, MAC: "02:00:00:00:00:02", VsockPort: 1024,
				QEMU: &local.QEMUSpec{
					Version:          current,
					MachineType:      "pc-q35-8.2",
					GuestCID:         3,
					FirmwareCode:     fw,
					FirmwareCodeSize: 4096,
					BackingImage:     base,
					BackingSize:      8192,
					BackingModTime:   baseInfo.ModTime(),
				},
			}
		})

		unsupported := func(err error) {
			GinkgoHelper()
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, vm.ErrSnapshotUnsupported)).To(BeTrue(), err.Error())
		}

		It("accepts a snapshot this host can load", func() {
			Expect(local.CheckQEMUSnapshot(spec, current, os.Stat)).To(Succeed())
		})

		It("accepts a newer QEMU", func() {
			Expect(local.CheckQEMUSnapshot(spec, local.QEMUVersion{Major: 9}, os.Stat)).To(Succeed())
		})

		It("refuses a snapshot that a QEMU did not make", func() {
			spec.QEMU = nil
			unsupported(local.CheckQEMUSnapshot(spec, current, os.Stat))
		})

		It("refuses a snapshot without a machine type", func() {
			spec.QEMU.MachineType = ""
			unsupported(local.CheckQEMUSnapshot(spec, current, os.Stat))
		})

		It("refuses an older QEMU", func() {
			unsupported(local.CheckQEMUSnapshot(spec, local.QEMUVersion{Major: 8, Minor: 1}, os.Stat))
		})

		It("refuses when the base image is gone", func() {
			Expect(os.Remove(spec.QEMU.BackingImage)).To(Succeed())
			err := local.CheckQEMUSnapshot(spec, current, os.Stat)
			unsupported(err)
			Expect(err).To(MatchError(ContainSubstring("gone")))
		})

		It("refuses a rebuilt base image", func() {
			later := spec.QEMU.BackingModTime.Add(time.Minute)
			Expect(os.Chtimes(spec.QEMU.BackingImage, later, later)).To(Succeed())
			unsupported(local.CheckQEMUSnapshot(spec, current, os.Stat))
		})

		It("refuses firmware of another size", func() {
			Expect(os.WriteFile(spec.QEMU.FirmwareCode, make([]byte, 2048), 0o600)).To(Succeed())
			unsupported(local.CheckQEMUSnapshot(spec, current, os.Stat))
		})
	})

	Describe("manifest", func() {
		It("keeps the QEMU spec", func() {
			mod := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
			spec := local.MachineSpec{
				CPUs: 2, MemoryBytes: 4 << 30, MAC: "02:00:00:00:00:02", VsockPort: 1024,
				QEMU: &local.QEMUSpec{
					Version: local.QEMUVersion{Major: 8, Minor: 2}, MachineType: "pc-q35-8.2", GuestCID: 9,
					FirmwareCode: "/fw", FirmwareCodeSize: 1, BackingImage: "/base", BackingSize: 2, BackingModTime: mod,
				},
			}
			got, err := local.SnapshotSpecRoundTrip(GinkgoT().TempDir(), runtime.GOOS, spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.QEMU).NotTo(BeNil())
			Expect(got.QEMU.BackingModTime.Equal(mod)).To(BeTrue())
			got.QEMU.BackingModTime = mod
			Expect(got).To(Equal(spec))
		})

		It("refuses a snapshot from another OS", func() {
			spec := local.MachineSpec{CPUs: 2, MemoryBytes: 4 << 30, MAC: "02:00:00:00:00:02", VsockPort: 1024}
			_, err := local.SnapshotSpecRoundTrip(GinkgoT().TempDir(), "plan9", spec)
			Expect(err).To(MatchError(ContainSubstring("plan9")))
		})

		It("accepts a manifest written before the OS was recorded", func() {
			spec := local.MachineSpec{CPUs: 2, MemoryBytes: 4 << 30, MAC: "02:00:00:00:00:02", VsockPort: 1024}
			got, err := local.SnapshotSpecRoundTrip(GinkgoT().TempDir(), "", spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.QEMU).To(BeNil())
		})
	})
})
