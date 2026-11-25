package orchestrator

import (
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	orchcfg "github.com/aholstenson/kvarn/internal/config/orchestrator"
)

var _ = Describe("resolveInteractivePolicy", func() {
	It("applies the built-in defaults when nothing is set", func() {
		policy, err := (&Cmd{}).resolveInteractivePolicy(orchcfg.Interactive{})
		Expect(err).NotTo(HaveOccurred())
		Expect(policy).To(Equal(InteractivePolicy{
			IdleSuspend:       defaultInteractiveIdleSuspend,
			SnapshotRetention: defaultInteractiveSnapshotRetention,
		}))
	})

	It("takes the file and lets a flag win over it", func() {
		policy, err := (&Cmd{InteractiveIdleSuspend: "0"}).resolveInteractivePolicy(orchcfg.Interactive{
			IdleSuspend:       "5m",
			SnapshotDir:       "/srv/kvarn/snapshots",
			SnapshotRetention: "48h",
			MaxSnapshotSize:   "20G",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.IdleSuspend).To(BeZero())
		Expect(policy.SnapshotDir).To(Equal("/srv/kvarn/snapshots"))
		Expect(policy.SnapshotRetention).To(Equal(48 * time.Hour))
		Expect(policy.MaxSnapshotBytes).To(Equal(int64(20) << 30))
	})

	It("refuses the temp directory as the snapshot root", func() {
		_, err := (&Cmd{InteractiveSnapshotDir: os.TempDir()}).resolveInteractivePolicy(orchcfg.Interactive{})
		Expect(err).To(MatchError(ContainSubstring("temp directory")))
	})

	It("reads the [interactive] table", func() {
		path := filepath.Join(GinkgoT().TempDir(), "orchestrator.toml")
		Expect(os.WriteFile(path, []byte(`
[interactive]
idle_suspend = "15m"
snapshot_dir = "/srv/snap"
snapshot_retention = "72h"
max_snapshot_size = "50G"
`), 0o644)).To(Succeed())
		cfg, err := orchcfg.Load(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Interactive).To(Equal(orchcfg.Interactive{
			IdleSuspend: "15m", SnapshotDir: "/srv/snap", SnapshotRetention: "72h", MaxSnapshotSize: "50G",
		}))
	})
})
