package orchestrator_test

import (
	"testing"
	"time"

	"github.com/aholstenson/kvarn/internal/logging"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestOrchestrator(t *testing.T) {
	RegisterFailHandler(Fail)
	logging.SetupForWriter(GinkgoWriter)
	// A run does real git work on the host (clones, bundles, commit checks),
	// so a job can take more than a second to finish when the whole
	// repository's tests run at once. A wait that passes returns as soon as
	// it passes, so only a failing wait takes the longer time.
	SetDefaultEventuallyTimeout(10 * time.Second)
	RunSpecs(t, "Orchestrator Suite")
}
