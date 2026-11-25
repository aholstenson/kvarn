package limits_test

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/config/limits"
	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
	"github.com/aholstenson/kvarn/internal/config/project"
)

var _ = Describe("ResolveInteractive", func() {
	It("uses the built-in interactive budget when nothing is set", func() {
		out := limits.ResolveInteractive(nil, modelcfg.Defaults{}, "auto")
		Expect(out.MaxCostUSD).To(Equal(limits.BuiltinInteractiveMaxCostUSD))
		Expect(out.MaxTurnCostUSD).To(Equal(limits.BuiltinInteractiveMaxTurnCostUSD))
		Expect(out.MaxCostCeilingUSD).To(Equal(4 * limits.BuiltinInteractiveMaxCostUSD))
		Expect(out.WarnThreshold).To(Equal(limits.BuiltinWarnThreshold))
		Expect(out.MaxValidationRetries).To(Equal(limits.BuiltinMaxValidationRetries))
	})

	It("never falls back to the job caps", func() {
		defaults := modelcfg.Defaults{
			MaxCostUSD: f(2),
			Jobs:       map[string]modelcfg.JobDefaults{"auto": {MaxCostUSD: f(3)}},
		}
		proj := &project.Project{
			MaxCostUSD: f(4),
			Jobs:       map[string]project.JobLimits{"auto": {MaxCostUSD: f(6)}},
		}
		out := limits.ResolveInteractive(proj, defaults, "auto")
		Expect(out.MaxCostUSD).To(Equal(limits.BuiltinInteractiveMaxCostUSD))
		Expect(out.MaxTurnCostUSD).To(Equal(limits.BuiltinInteractiveMaxTurnCostUSD))
	})

	It("uses defaults.interactive over the built-ins", func() {
		defaults := modelcfg.Defaults{Interactive: modelcfg.InteractiveDefaults{
			MaxCostUSD:        f(30),
			MaxTurnCostUSD:    f(3),
			MaxCostCeilingUSD: f(60),
		}}
		out := limits.ResolveInteractive(nil, defaults, "auto")
		Expect(out.MaxCostUSD).To(Equal(30.0))
		Expect(out.MaxTurnCostUSD).To(Equal(3.0))
		Expect(out.MaxCostCeilingUSD).To(Equal(60.0))
	})

	It("uses projects.<name>.interactive over defaults.interactive, key by key", func() {
		defaults := modelcfg.Defaults{Interactive: modelcfg.InteractiveDefaults{
			MaxCostUSD:     f(30),
			MaxTurnCostUSD: f(3),
		}}
		proj := &project.Project{Interactive: project.InteractiveLimits{MaxCostUSD: f(50)}}
		out := limits.ResolveInteractive(proj, defaults, "auto")
		Expect(out.MaxCostUSD).To(Equal(50.0))
		Expect(out.MaxTurnCostUSD).To(Equal(3.0), "the project does not set it")
	})

	It("derives the ceiling from the resolved session total when no layer sets it", func() {
		proj := &project.Project{Interactive: project.InteractiveLimits{MaxCostUSD: f(50)}}
		out := limits.ResolveInteractive(proj, modelcfg.Defaults{}, "auto")
		Expect(out.MaxCostCeilingUSD).To(Equal(200.0))
	})

	It("raises a ceiling from another layer to the session total", func() {
		defaults := modelcfg.Defaults{Interactive: modelcfg.InteractiveDefaults{MaxCostCeilingUSD: f(40)}}
		proj := &project.Project{Interactive: project.InteractiveLimits{MaxCostUSD: f(50)}}
		out := limits.ResolveInteractive(proj, defaults, "auto")
		Expect(out.MaxCostCeilingUSD).To(Equal(50.0))
	})

	It("takes the warn threshold from defaults, as for a job", func() {
		out := limits.ResolveInteractive(nil, modelcfg.Defaults{WarnThreshold: f(0.5)}, "auto")
		Expect(out.WarnThreshold).To(Equal(0.5))
	})

	It("falls back to the job chain for validation retries", func() {
		defaults := modelcfg.Defaults{
			Jobs: map[string]modelcfg.JobDefaults{"fix": {MaxValidationRetries: i(7)}},
		}
		Expect(limits.ResolveInteractive(nil, defaults, "fix").MaxValidationRetries).To(Equal(7))

		defaults.Interactive.MaxValidationRetries = i(1)
		Expect(limits.ResolveInteractive(nil, defaults, "fix").MaxValidationRetries).To(Equal(1))

		proj := &project.Project{Interactive: project.InteractiveLimits{MaxValidationRetries: i(0)}}
		Expect(limits.ResolveInteractive(proj, defaults, "fix").MaxValidationRetries).To(Equal(0))
	})
})

var _ = Describe("ValidateRaise", func() {
	It("accepts a total above the spend and up to the ceiling", func() {
		Expect(limits.ValidateRaise(40, 20, 80)).To(Succeed())
		Expect(limits.ValidateRaise(80, 20, 80)).To(Succeed())
	})

	It("accepts a lower total that is still above the spend", func() {
		Expect(limits.ValidateRaise(10, 5, 80)).To(Succeed())
	})

	It("refuses a total above the ceiling", func() {
		err := limits.ValidateRaise(81, 20, 80)
		Expect(errors.Is(err, limits.ErrRaiseAboveCeiling)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("$80.00"))
	})

	It("refuses a total at or below the spend", func() {
		Expect(errors.Is(limits.ValidateRaise(20, 20, 80), limits.ErrRaiseBelowSpend)).To(BeTrue())
		Expect(errors.Is(limits.ValidateRaise(10, 20, 80), limits.ErrRaiseBelowSpend)).To(BeTrue())
	})

	It("refuses a total that is not a positive amount", func() {
		Expect(errors.Is(limits.ValidateRaise(0, 0, 80), limits.ErrRaiseNotPositive)).To(BeTrue())
		Expect(errors.Is(limits.ValidateRaise(-1, 0, 80), limits.ErrRaiseNotPositive)).To(BeTrue())
	})
})
