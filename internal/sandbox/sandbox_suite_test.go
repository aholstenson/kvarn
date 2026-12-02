package sandbox_test

import (
	"os"
	"testing"

	"github.com/aholstenson/kvarn/internal/logging"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestSandbox(t *testing.T) {
	RegisterFailHandler(Fail)
	logging.SetupForWriter(GinkgoWriter)
	RunSpecs(t, "Sandbox Suite")
}

// The specs run real git as a stand-in for the guest, and a guest has no
// global or system config of its own. Settings on the machine that runs the
// specs, such as merge.ff=only or commit.gpgsign, must not change what git
// does here.
var _ = BeforeSuite(func() {
	Expect(os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)).To(Succeed())
	Expect(os.Setenv("GIT_CONFIG_NOSYSTEM", "1")).To(Succeed())
})
