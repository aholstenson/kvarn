package limits

import (
	"errors"
	"fmt"
	"math"

	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
	"github.com/aholstenson/kvarn/internal/config/project"
)

// Built-in budget of an interactive session. These apply only when neither
// the project nor [defaults.interactive] sets a value. A chat holds many
// turns, so its total is larger than the cap of one job run, and each turn is
// capped so that one runaway turn cannot take the whole total.
const (
	BuiltinInteractiveMaxCostUSD     = 20.00
	BuiltinInteractiveMaxTurnCostUSD = 5.00
	// BuiltinInteractiveCeilingFactor gives the ceiling when no layer sets
	// one: this many times the resolved session total.
	BuiltinInteractiveCeilingFactor = 4.0
)

// Interactive is the resolved budget of one interactive session.
type Interactive struct {
	// MaxCostUSD is the session total: the cap on the spend of all turns,
	// across suspends and orchestrator restarts. A raise replaces it for one
	// session; see ValidateRaise.
	MaxCostUSD float64
	// MaxTurnCostUSD is the cap on the spend of one turn. When a turn reaches
	// it, the turn stops and the session waits for the next message.
	MaxTurnCostUSD float64
	// MaxCostCeilingUSD is the highest value MaxCostUSD may be raised to. It
	// is never less than MaxCostUSD.
	MaxCostCeilingUSD float64
	// WarnThreshold is the fraction of MaxCostUSD at which the soft warning
	// fires, as for a job.
	WarnThreshold float64
	// MaxValidationRetries is how many more agent passes a submit may run
	// after a required validation step fails.
	MaxValidationRetries int
}

// ResolveInteractive produces the budget of an interactive session in proj,
// which runs the agent mode named by mode. Each value is taken from the first
// layer that sets it:
//
//  1. projects.<name>.interactive
//  2. defaults.interactive
//  3. the built-in interactive defaults
//
// The caps never fall back to the job caps (max_cost_usd at the top of a
// project or of [defaults], or a [jobs.<mode>] block), because a chat of many
// turns spends on a different scale than one job run. The ceiling has one
// more step: without a configured value it is BuiltinInteractiveCeilingFactor
// times the resolved session total. A configured ceiling below the resolved
// session total, which can happen when the two come from different layers, is
// raised to the session total.
//
// MaxValidationRetries is the exception that does fall back: without a value
// in either interactive block, it is what Resolve gives a job of the same
// mode, because a submit runs the same validation as a job.
//
// WarnThreshold is defaults.warn_threshold, then the built-in, as for a job.
//
// proj may be nil and defaults may be zero.
func ResolveInteractive(proj *project.Project, defaults modelcfg.Defaults, mode string) Interactive {
	var pi project.InteractiveLimits
	if proj != nil {
		pi = proj.Interactive
	}
	di := defaults.Interactive
	job := Resolve(proj, defaults, mode)

	out := Interactive{
		MaxCostUSD:           firstFloat(BuiltinInteractiveMaxCostUSD, pi.MaxCostUSD, di.MaxCostUSD),
		MaxTurnCostUSD:       firstFloat(BuiltinInteractiveMaxTurnCostUSD, pi.MaxTurnCostUSD, di.MaxTurnCostUSD),
		WarnThreshold:        job.WarnThreshold,
		MaxValidationRetries: job.MaxValidationRetries,
	}
	out.MaxCostCeilingUSD = firstFloat(out.MaxCostUSD*BuiltinInteractiveCeilingFactor, pi.MaxCostCeilingUSD, di.MaxCostCeilingUSD)
	out.MaxCostCeilingUSD = math.Max(out.MaxCostCeilingUSD, out.MaxCostUSD)
	switch {
	case pi.MaxValidationRetries != nil:
		out.MaxValidationRetries = *pi.MaxValidationRetries
	case di.MaxValidationRetries != nil:
		out.MaxValidationRetries = *di.MaxValidationRetries
	}
	return out
}

// firstFloat returns the first non-nil value, or fallback when all are nil.
func firstFloat(fallback float64, vals ...*float64) float64 {
	for _, v := range vals {
		if v != nil {
			return *v
		}
	}
	return fallback
}

// Errors ValidateRaise returns. A caller maps all of them to an invalid
// argument: the request asks for a budget the session may not have.
var (
	ErrRaiseNotPositive  = errors.New("the budget must be a positive amount")
	ErrRaiseAboveCeiling = errors.New("the budget is above the ceiling")
	ErrRaiseBelowSpend   = errors.New("the budget is not above what the session has spent")
)

// ValidateRaise checks a request to set the session total of an interactive
// session to maxUSD, when the session has spent spentUSD and its ceiling is
// ceilingUSD. The new total must be a positive, finite amount, not above the
// ceiling, and above the spend, because a total at or below the spend stops
// the next turn before it starts.
//
// A value below the current total is accepted when it passes these checks:
// a client can also lower the budget of a session.
//
// The returned error wraps one of the ErrRaise errors and says the numbers.
func ValidateRaise(maxUSD, spentUSD, ceilingUSD float64) error {
	switch {
	case !(maxUSD > 0) || math.IsInf(maxUSD, 1):
		return fmt.Errorf("%w, got %v", ErrRaiseNotPositive, maxUSD)
	case maxUSD > ceilingUSD:
		return fmt.Errorf("%w: $%.2f asked, the ceiling is $%.2f", ErrRaiseAboveCeiling, maxUSD, ceilingUSD)
	case maxUSD <= spentUSD:
		return fmt.Errorf("%w: $%.2f asked, $%.2f spent", ErrRaiseBelowSpend, maxUSD, spentUSD)
	}
	return nil
}
