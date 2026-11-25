package cost

import (
	"context"
	"fmt"
	"sync"

	llms "github.com/aholstenson/llms-go"
)

// Tracker is the single source of truth for an in-flight job's LLM spend.
// It wraps an llms-go MetricsRecorder that captures per-service token usage as
// provider calls complete, and combines it with a PricingManager to translate
// tokens into USD. Every method is safe to call concurrently.
//
// An interactive session also uses a turn window: BeginTurn and EndTurn
// bracket one turn, and TrackerOpts.TurnMaxUSD caps the spend inside it. The
// total keeps counting across turns; the turn cap only measures what was spent
// since the window opened.
type Tracker struct {
	recorder *llms.DefaultMetricsRecorder
	pricing  *llms.PricingManager
	cancel   context.CancelCauseFunc
	// prior is the spend recorded before this tracker existed. It is added to
	// every snapshot, so the budget covers the whole session and not only
	// the calls of this process.
	prior Report

	mu sync.Mutex
	// limit is guarded by mu, because SetMaxUSD can change it while a turn
	// runs.
	limit          Limit
	warnFired      bool
	warnConsumed   bool
	overFired      bool
	onWarning      func(Report)
	onOverBudget   func(Report)
	lastWarnReport Report

	turnMaxUSD    float64
	onTurnOver    func(TurnReport)
	turnActive    bool
	turnStartUSD  float64
	turnOverFired bool
}

// TurnReport is the spend of one turn window when its cap is reached.
type TurnReport struct {
	// Total is the snapshot of the whole session at that moment.
	Total Report
	// TurnUSD is what the turn spent since BeginTurn.
	TurnUSD float64
	// TurnMaxUSD is the turn cap.
	TurnMaxUSD float64
}

// TrackerOpts configures a Tracker.
type TrackerOpts struct {
	// Pricing supplies USD-per-million rates. May be nil; without pricing, the
	// tracker still records token totals but USD always reads 0.
	Pricing *llms.PricingManager
	// Limit defines the budget. A zero MaxUSD disables enforcement.
	Limit Limit
	// Cancel is called once when MaxUSD is reached, with ErrBudgetExceeded as
	// the cause. May be nil; the caller is then responsible for noticing.
	Cancel context.CancelCauseFunc
	// OnWarning fires once, the first time spend crosses Limit.MaxUSD *
	// Limit.WarnFraction. The Report passed in is the snapshot at the moment
	// of crossing. May be nil.
	OnWarning func(Report)
	// OnOverBudget fires once, immediately before Cancel is invoked. May be
	// nil.
	OnOverBudget func(Report)
	// Prior is the spend of earlier turns or earlier processes of the same
	// session. Every snapshot includes it, and the limit applies to the sum.
	// Its USD figures are kept as recorded, because the tokens were paid at
	// the prices of that time. A prior spend at or above the warn threshold
	// counts as a warning that already fired: OnWarning does not fire again,
	// but the agent still gets the warning note once. A prior spend at or
	// above MaxUSD cancels at the first CheckBudget.
	Prior Report
	// TurnMaxUSD caps the spend of one turn window, between BeginTurn and
	// EndTurn. When a turn reaches it, Cancel is called with
	// ErrTurnBudgetExceeded. A non-positive value disables the turn cap.
	// Outside a turn window nothing counts toward it.
	TurnMaxUSD float64
	// OnTurnOverBudget fires once per turn window, immediately before Cancel
	// is called with ErrTurnBudgetExceeded. May be nil.
	OnTurnOverBudget func(TurnReport)
}

// NewTracker builds a Tracker from the given options.
func NewTracker(opts TrackerOpts) *Tracker {
	t := &Tracker{
		recorder:     llms.NewMetricsRecorder(),
		pricing:      opts.Pricing,
		limit:        opts.Limit,
		cancel:       opts.Cancel,
		onWarning:    opts.OnWarning,
		onOverBudget: opts.OnOverBudget,
		prior:        cloneReport(opts.Prior),
		turnMaxUSD:   opts.TurnMaxUSD,
		onTurnOver:   opts.OnTurnOverBudget,
	}
	if l := opts.Limit; l.MaxUSD > 0 && l.WarnFraction > 0 && opts.Prior.TotalUSD >= l.MaxUSD*l.WarnFraction {
		t.warnFired = true
		t.lastWarnReport = t.prior
	}
	return t
}

// cloneReport copies r so that a caller that changes its map later cannot
// change the tracker's prior spend.
func cloneReport(r Report) Report {
	out := r
	if r.PerModel != nil {
		out.PerModel = make(map[string]ModelCost, len(r.PerModel))
		for k, v := range r.PerModel {
			out.PerModel[k] = v
		}
	}
	return out
}

// Recorder returns the underlying MetricsRecorder. Pass it through
// llms.WithMetrics so each provider call accrues to this tracker.
func (t *Tracker) Recorder() llms.MetricsRecorder { return t.recorder }

// Limit returns the configured budget. Useful for warning text and UI. After
// SetMaxUSD it returns the new budget.
func (t *Tracker) Limit() Limit {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.limit
}

// Snapshot returns the current totals across all models, computed from the
// underlying recorder and the configured pricing manager.
func (t *Tracker) Snapshot() Report {
	stats := t.recorder.GetStats()
	var costs map[string]float64
	if t.pricing != nil {
		costs = t.pricing.CalculateCosts(stats)
	}

	perModel := make(map[string]ModelCost, len(stats.Success))
	var totalUSD float64
	var input, output, cached int64

	for service, counters := range stats.Success {
		in := int64(counters["input_tokens"])
		out := int64(counters["output_tokens"])
		c := int64(counters["cached_read_tokens"])
		var modelCost float64
		if costs != nil {
			modelCost = costs[service]
		}
		perModel[service] = ModelCost{
			ModelID:      service,
			InputTokens:  in,
			OutputTokens: out,
			CachedTokens: c,
			TotalUSD:     modelCost,
		}
		totalUSD += modelCost
		input += in
		output += out
		cached += c
	}

	// The prior spend is added per model, so a model used both before and
	// after a restart shows one entry with the sum of both.
	for service, prev := range t.prior.PerModel {
		cur := perModel[service]
		cur.ModelID = service
		cur.InputTokens += prev.InputTokens
		cur.OutputTokens += prev.OutputTokens
		cur.CachedTokens += prev.CachedTokens
		cur.TotalUSD += prev.TotalUSD
		perModel[service] = cur
	}
	// The totals come from the prior report and not from its PerModel sum,
	// because a report can carry totals without a per-model breakdown.
	input += t.prior.InputTokens
	output += t.prior.OutputTokens
	cached += t.prior.CachedTokens
	totalUSD += t.prior.TotalUSD

	return Report{
		InputTokens:  input,
		OutputTokens: output,
		CachedTokens: cached,
		TotalUSD:     totalUSD,
		PerModel:     perModel,
	}
}

// OverBudget reports whether the configured budget has been reached or
// exceeded. Returns false when no limit is set.
func (t *Tracker) OverBudget() bool {
	limit := t.Limit()
	if limit.MaxUSD <= 0 {
		return false
	}
	return t.Snapshot().TotalUSD >= limit.MaxUSD
}

// RemainingBudget returns MaxUSD minus current spend. Negative when over
// budget. Returns 0 when no limit is set.
func (t *Tracker) RemainingBudget() float64 {
	limit := t.Limit()
	if limit.MaxUSD <= 0 {
		return 0
	}
	return limit.MaxUSD - t.Snapshot().TotalUSD
}

// CheckBudget recomputes the snapshot, fires the warning callback if the warn
// threshold was just crossed, and triggers ctx cancellation when the hard
// limit is reached. Both transitions only ever fire once, until SetMaxUSD
// arms them again. Inside a turn window it also cancels with
// ErrTurnBudgetExceeded when the turn reaches TurnMaxUSD, once per window.
// When both caps are reached at once, only the session total is reported.
// Safe to call from any goroutine.
func (t *Tracker) CheckBudget() {
	t.mu.Lock()
	limited := t.limit.MaxUSD > 0
	turnLimited := t.turnActive && t.turnMaxUSD > 0 && !t.turnOverFired
	t.mu.Unlock()
	if !limited && !turnLimited {
		return
	}
	report := t.Snapshot()

	t.mu.Lock()
	fireWarn := false
	fireOver := false
	fireTurn := false
	var turn TurnReport

	if t.limit.MaxUSD > 0 && !t.overFired && report.TotalUSD >= t.limit.MaxUSD {
		t.overFired = true
		fireOver = true
	}
	if !fireOver && t.turnActive && t.turnMaxUSD > 0 && !t.turnOverFired {
		if spent := report.TotalUSD - t.turnStartUSD; spent >= t.turnMaxUSD {
			t.turnOverFired = true
			fireTurn = true
			turn = TurnReport{Total: report, TurnUSD: spent, TurnMaxUSD: t.turnMaxUSD}
		}
	}

	if t.limit.MaxUSD > 0 && !t.warnFired && t.limit.WarnFraction > 0 {
		threshold := t.limit.MaxUSD * t.limit.WarnFraction
		if report.TotalUSD >= threshold {
			t.warnFired = true
			t.lastWarnReport = report
			fireWarn = true
		}
	}
	onWarning := t.onWarning
	onOverBudget := t.onOverBudget
	onTurnOver := t.onTurnOver
	cancel := t.cancel
	t.mu.Unlock()

	if fireWarn && onWarning != nil {
		onWarning(report)
	}
	if fireOver {
		if onOverBudget != nil {
			onOverBudget(report)
		}
		if cancel != nil {
			cancel(ErrBudgetExceeded)
		}
	}
	if fireTurn {
		if onTurnOver != nil {
			onTurnOver(turn)
		}
		if cancel != nil {
			cancel(ErrTurnBudgetExceeded)
		}
	}
}

// BeginTurn opens a turn window: from now on, the spend since this call counts
// toward TurnMaxUSD. It arms the turn cap again after an earlier turn reached
// it. A window that is already open restarts from the current spend.
func (t *Tracker) BeginTurn() {
	total := t.Snapshot().TotalUSD
	t.mu.Lock()
	defer t.mu.Unlock()
	t.turnActive = true
	t.turnStartUSD = total
	t.turnOverFired = false
}

// EndTurn closes the turn window. Spend after it, such as the summary of a
// submit, counts toward the session total only.
func (t *Tracker) EndTurn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.turnActive = false
}

// TurnSpent returns what the open turn window has spent, or 0 when no window
// is open.
func (t *Tracker) TurnSpent() float64 {
	total := t.Snapshot().TotalUSD
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.turnActive {
		return 0
	}
	return total - t.turnStartUSD
}

// SetMaxUSD replaces the session total, for a client that raises the budget
// of an interactive session. It does not check the value against a ceiling;
// limits.ValidateRaise does that before the call. It returns the new limit.
//
// The new total arms the caps again relative to itself:
//
//   - When the spend is below the new total, the over-budget transition can
//     fire again, so the next turn may run until it reaches the new total.
//   - When the spend is below the new warn threshold, the warning can fire
//     again: OnWarning runs and the agent gets a new note when the spend
//     crosses it.
//   - When the spend is already at or above the new warn threshold, the
//     warning counts as fired, as for a Prior spend: OnWarning does not run,
//     but the agent gets one note with the new numbers.
//
// A non-positive value disables enforcement, as in Limit.
func (t *Tracker) SetMaxUSD(maxUSD float64) Limit {
	report := t.Snapshot()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.limit.MaxUSD = maxUSD
	if maxUSD <= 0 || report.TotalUSD < maxUSD {
		t.overFired = false
	}
	threshold := maxUSD * t.limit.WarnFraction
	switch {
	case maxUSD <= 0 || t.limit.WarnFraction <= 0:
		t.warnFired, t.warnConsumed = false, false
	case report.TotalUSD < threshold:
		t.warnFired, t.warnConsumed = false, false
	default:
		t.warnFired, t.warnConsumed = true, false
		t.lastWarnReport = report
	}
	return t.limit
}

// ConsumeWarning returns the budget-warning note exactly once, after the warn
// threshold has been crossed. It is intended to be appended to the next tool
// result the model sees so the agent can self-regulate (finish current work,
// avoid spawning more sub-agents). Subsequent calls return ("", false).
func (t *Tracker) ConsumeWarning() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.warnFired || t.warnConsumed {
		return "", false
	}
	t.warnConsumed = true
	pct := 0.0
	if t.limit.MaxUSD > 0 {
		pct = (t.lastWarnReport.TotalUSD / t.limit.MaxUSD) * 100
	}
	return fmt.Sprintf(
		"[Budget warning: $%.2f of $%.2f used (%.0f%%). Wrap up: finish the current change, do not start new work, do not spawn additional sub-agents.]",
		t.lastWarnReport.TotalUSD, t.limit.MaxUSD, pct,
	), true
}
