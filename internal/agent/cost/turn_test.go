package cost_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"

	llms "github.com/aholstenson/llms-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/agent/cost"
)

// spendModel is a priced model; unit is what one million of its input tokens
// cost, measured once so the specs below do not depend on the price table.
const spendModel = "anthropic/claude-haiku-4-5"

func spend(t *cost.Tracker, units int) {
	recordUsage(t, spendModel, units*1_000_000, 0, 0)
}

var _ = Describe("Tracker turn window and raise", func() {
	var (
		pricing *llms.PricingManager
		unit    float64
	)

	BeforeEach(func() {
		pricing = llms.NewPricingManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
		probe := cost.NewTracker(cost.TrackerOpts{Pricing: pricing})
		spend(probe, 1)
		unit = probe.Snapshot().TotalUSD
		Expect(unit).To(BeNumerically(">", 0))
	})

	Describe("turn cap", func() {
		It("cancels with ErrTurnBudgetExceeded once the turn reaches its cap", func() {
			ctx, cancel := context.WithCancelCause(context.Background())
			var reports []cost.TurnReport
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:          pricing,
				Limit:            cost.Limit{MaxUSD: 100 * unit},
				TurnMaxUSD:       2.5 * unit,
				Cancel:           cancel,
				OnTurnOverBudget: func(r cost.TurnReport) { reports = append(reports, r) },
			})

			t.BeginTurn()
			spend(t, 2)
			t.CheckBudget()
			Expect(ctx.Err()).NotTo(HaveOccurred())
			Expect(t.TurnSpent()).To(BeNumerically("~", 2*unit, 1e-9))

			spend(t, 1)
			t.CheckBudget()
			t.CheckBudget()
			Expect(errors.Is(context.Cause(ctx), cost.ErrTurnBudgetExceeded)).To(BeTrue())
			Expect(reports).To(HaveLen(1), "the turn cap fires once per window")
			Expect(reports[0].TurnUSD).To(BeNumerically("~", 3*unit, 1e-9))
			Expect(reports[0].TurnMaxUSD).To(BeNumerically("~", 2.5*unit, 1e-9))
			Expect(t.OverBudget()).To(BeFalse(), "the session total is not spent")
		})

		It("measures each turn from its own start while the total keeps counting", func() {
			var causes []error
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:    pricing,
				Limit:      cost.Limit{MaxUSD: 100 * unit},
				TurnMaxUSD: 2.5 * unit,
				Cancel:     func(c error) { causes = append(causes, c) },
			})

			t.BeginTurn()
			spend(t, 2)
			t.CheckBudget()
			t.EndTurn()

			t.BeginTurn()
			spend(t, 2)
			t.CheckBudget()
			Expect(causes).To(BeEmpty(), "two turns of 2 units each stay under a 2.5 unit cap")
			Expect(t.Snapshot().TotalUSD).To(BeNumerically("~", 4*unit, 1e-9))

			spend(t, 1)
			t.CheckBudget()
			Expect(causes).To(ConsistOf(cost.ErrTurnBudgetExceeded))
			t.EndTurn()

			t.BeginTurn()
			spend(t, 1)
			t.CheckBudget()
			Expect(causes).To(HaveLen(1), "BeginTurn arms the cap again")
		})

		It("does not count spend outside a turn window", func() {
			var causes []error
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:    pricing,
				TurnMaxUSD: unit,
				Cancel:     func(c error) { causes = append(causes, c) },
			})
			spend(t, 5)
			t.CheckBudget()
			Expect(causes).To(BeEmpty())
			Expect(t.TurnSpent()).To(BeZero())
		})

		It("reports only the session total when both caps are reached at once", func() {
			var causes []error
			turnFired := false
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:          pricing,
				Limit:            cost.Limit{MaxUSD: 2 * unit},
				TurnMaxUSD:       2 * unit,
				Cancel:           func(c error) { causes = append(causes, c) },
				OnTurnOverBudget: func(cost.TurnReport) { turnFired = true },
			})
			t.BeginTurn()
			spend(t, 3)
			t.CheckBudget()
			Expect(causes).To(ConsistOf(cost.ErrBudgetExceeded))
			Expect(turnFired).To(BeFalse())
		})
	})

	Describe("SetMaxUSD", func() {
		It("arms the over-budget state again so the next turn may run", func() {
			var causes []error
			overs := 0
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:      pricing,
				Limit:        cost.Limit{MaxUSD: 2 * unit},
				Cancel:       func(c error) { causes = append(causes, c) },
				OnOverBudget: func(cost.Report) { overs++ },
			})
			spend(t, 2)
			t.CheckBudget()
			Expect(causes).To(ConsistOf(cost.ErrBudgetExceeded))
			Expect(t.OverBudget()).To(BeTrue())

			limit := t.SetMaxUSD(4 * unit)
			Expect(limit.MaxUSD).To(BeNumerically("~", 4*unit, 1e-9))
			Expect(t.Limit().MaxUSD).To(BeNumerically("~", 4*unit, 1e-9))
			Expect(t.OverBudget()).To(BeFalse())
			Expect(t.RemainingBudget()).To(BeNumerically("~", 2*unit, 1e-9))

			spend(t, 1)
			t.CheckBudget()
			Expect(causes).To(HaveLen(1))

			spend(t, 1)
			t.CheckBudget()
			Expect(causes).To(HaveLen(2), "the raised total is enforced")
			Expect(overs).To(Equal(2))
		})

		It("fires the warning again relative to the new total", func() {
			var warnings []cost.Report
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:   pricing,
				Limit:     cost.Limit{MaxUSD: 10 * unit, WarnFraction: 0.5},
				OnWarning: func(r cost.Report) { warnings = append(warnings, r) },
			})
			spend(t, 5)
			t.CheckBudget()
			Expect(warnings).To(HaveLen(1))
			_, ok := t.ConsumeWarning()
			Expect(ok).To(BeTrue())

			t.SetMaxUSD(20 * unit)
			_, ok = t.ConsumeWarning()
			Expect(ok).To(BeFalse(), "5 of 20 is under the new threshold")

			spend(t, 5)
			t.CheckBudget()
			Expect(warnings).To(HaveLen(2))
			note, ok := t.ConsumeWarning()
			Expect(ok).To(BeTrue())
			Expect(note).To(ContainSubstring("50%"))
		})

		It("counts the warning as fired when the spend is already past the new threshold", func() {
			warnings := 0
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:   pricing,
				Limit:     cost.Limit{MaxUSD: 10 * unit, WarnFraction: 0.5},
				OnWarning: func(cost.Report) { warnings++ },
			})
			spend(t, 9)
			t.CheckBudget()
			_, _ = t.ConsumeWarning()

			t.SetMaxUSD(12 * unit)
			t.CheckBudget()
			Expect(warnings).To(Equal(1), "OnWarning does not run again")
			note, ok := t.ConsumeWarning()
			Expect(ok).To(BeTrue(), "the agent gets one note with the new numbers")
			Expect(note).To(ContainSubstring("75%"))
		})

		It("is safe to call while turns check the budget", func() {
			t := cost.NewTracker(cost.TrackerOpts{
				Pricing:    pricing,
				Limit:      cost.Limit{MaxUSD: 1000 * unit, WarnFraction: 0.8},
				TurnMaxUSD: 500 * unit,
				Cancel:     func(error) {},
			})
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(2)
				go func() {
					defer wg.Done()
					for n := 0; n < 100; n++ {
						t.BeginTurn()
						spend(t, 1)
						t.CheckBudget()
						_ = t.OverBudget()
						t.EndTurn()
					}
				}()
				go func(g int) {
					defer wg.Done()
					for n := 0; n < 100; n++ {
						t.SetMaxUSD(float64(1000+g+n) * unit)
						_ = t.Limit()
						_, _ = t.ConsumeWarning()
					}
				}(g)
			}
			wg.Wait()
		})
	})
})
