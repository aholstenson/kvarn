package orchestrator

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/agent/cost"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/config/apikey"
	"github.com/aholstenson/kvarn/internal/config/credential"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/limits"
	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
	orchcfg "github.com/aholstenson/kvarn/internal/config/orchestrator"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/config/secret"
	"github.com/aholstenson/kvarn/internal/dispatch"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/observability/metrics"
	"github.com/aholstenson/kvarn/internal/observability/reqid"
	"github.com/aholstenson/kvarn/internal/orchestrator/auth"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/preview/snapshot"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/sandbox/cache"
	"github.com/aholstenson/kvarn/internal/sandbox/transfer"
	"github.com/aholstenson/kvarn/internal/scm"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/scm/mirror"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
	llms "github.com/aholstenson/llms-go"
	"go.opentelemetry.io/otel/metric"
	otelnoop "go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// worklogEntry is one line in the per-job work log posted as a PR comment.
type worklogEntry struct {
	kind    worklogKind
	toolID  string
	args    string
	text    string
	isError bool
}

type worklogKind int

const (
	worklogText worklogKind = iota
	worklogToolUse
	worklogToolError
)

// worklogCollector accumulates agent progress events for later use in the PR
// comment. Safe for concurrent appends from the streaming callback.
type worklogCollector struct {
	mu      sync.Mutex
	entries []worklogEntry
}

func (w *worklogCollector) appendText(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	w.mu.Lock()
	w.entries = append(w.entries, worklogEntry{kind: worklogText, text: text})
	w.mu.Unlock()
}

func (w *worklogCollector) appendToolUse(toolID, args string) {
	w.mu.Lock()
	w.entries = append(w.entries, worklogEntry{kind: worklogToolUse, toolID: toolID, args: args})
	w.mu.Unlock()
}

func (w *worklogCollector) appendToolError(toolID, errLine string) {
	w.mu.Lock()
	w.entries = append(w.entries, worklogEntry{kind: worklogToolError, toolID: toolID, text: errLine, isError: true})
	w.mu.Unlock()
}

// dropFirst drops the first n entries, for a log whose oldest entries were
// delivered while newer ones came in.
func (w *worklogCollector) dropFirst(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n = min(n, len(w.entries))
	w.entries = append([]worklogEntry(nil), w.entries[n:]...)
}

func (w *worklogCollector) snapshot() []worklogEntry {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]worklogEntry, len(w.entries))
	copy(out, w.entries)
	return out
}

// shortArgs trims a tool-call arguments JSON blob to a single-line preview.
func shortArgs(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 80 {
		return s[:79] + "…"
	}
	return s
}

// firstLine returns the first non-empty line of s, trimmed.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

// commentSections says what the optional parts of a delivery's PR comment
// carry. All of it is resolved per job from project and user config; the values
// travel together because every comment formatter needs the same answers.
type commentSections struct {
	// header is the header configured for the kind of comment being built,
	// already expanded against this run. Empty when no layer configured one for
	// that kind, or when the template failed and was dropped.
	header  string
	worklog bool
	cost    bool
	quote   forgeconfig.QuoteMode
}

// Every comment a delivery posts is ordered outcome first, provenance last: the
// result is bounded and is what a reviewer opened the comment for, while the
// request that started the run is arbitrary-length user text. Leading with the
// request pushes the answer off the screen on exactly the runs — long briefs,
// pasted specs — where the answer matters most.
//
// The operator's header sits above even the outcome. It is a line or two of
// identifiers tying the run to whatever asked for it, and it is only worth
// configuring if a reader meets it before anything else. Each comment below
// takes its own header: they are read in different situations — a change nobody
// has seen, a thread that already has the context, a verdict on someone else's
// work — and one wording for all three fits none of them well.

// formatWorklogComment renders the comment posted alongside a new pull request:
// the task that was given, and the collapsible work log and cost sections. The
// agent's own account of the change is the pull request body, so it is not
// repeated here.
func formatWorklogComment(prompt string, entries []worklogEntry, sections commentSections, report cost.Report) string {
	var sb strings.Builder
	writeHeader(&sb, sections.header)
	writeQuotedRequest(&sb, "Task", prompt, sections.quote)
	writeWorklog(&sb, sections.worklog, entries)
	writeCostSection(&sb, sections.cost, report)
	return finishComment(&sb)
}

// formatFollowupComment renders the comment posted after a feedback run: the
// agent's own account of what it changed, the feedback that prompted it, and
// the same work log / cost sections a fresh run posts.
func formatFollowupComment(
	feedback, summary, prNote string, entries []worklogEntry, sections commentSections, report cost.Report,
) string {
	var sb strings.Builder
	writeHeader(&sb, sections.header)
	writeSection(&sb, "Changes", summary)
	if prNote = strings.TrimSpace(prNote); prNote != "" {
		writeVerbatim(&sb, "_"+prNote+"_")
	}
	writeQuotedRequest(&sb, "Feedback addressed", feedback, sections.quote)
	writeWorklog(&sb, sections.worklog, entries)
	writeCostSection(&sb, sections.cost, report)
	return finishComment(&sb)
}

// finishComment trims the assembled body. Every section writes its own leading
// blank line so it does not depend on what came before it, which leaves the
// first one to trim rather than each section having to know it is first.
func finishComment(sb *strings.Builder) string {
	return strings.TrimSpace(sb.String())
}

// writeHeader appends the operator's header verbatim, with no heading of its
// own: it is free-form markdown an operator wrote, and wrapping it in a "##" of
// kvarn's choosing would fight whatever structure they gave it.
func writeHeader(sb *strings.Builder, header string) {
	writeVerbatim(sb, header)
}

// writeVerbatim appends markdown that already carries whatever structure it
// wants, under no heading of kvarn's, or nothing when there is nothing to say.
func writeVerbatim(sb *strings.Builder, body string) {
	if body = strings.TrimSpace(body); body == "" {
		return
	}
	fmt.Fprintf(sb, "\n\n%s", body)
}

// writeSection appends a level-2 section, or nothing when there is no body to
// put under the heading.
func writeSection(sb *strings.Builder, heading, body string) {
	if body = strings.TrimSpace(body); body == "" {
		return
	}
	fmt.Fprintf(sb, "\n\n## %s\n\n%s", heading, body)
}

// The point past which QuoteAuto folds a request away. A request that fits
// inside these reads as one glance of context; past them it is a wall of text
// between the reader and the next section.
const (
	quoteAutoMaxLines = 3
	quoteAutoMaxRunes = 280
)

// quoteTeaserRunes is how much of the first line survives into the summary of a
// folded request, which has to stay on one line to be worth reading.
const quoteTeaserRunes = 80

// writeQuotedRequest appends the request that started the run — the task, or
// the feedback a follow-up addressed — under the given heading, folded away
// according to mode.
//
// A folded request keeps its first line in the summary: collapsing is meant to
// stop a long brief from filling the screen, not to make the reader open a
// block to find out whether it is the one they are looking for.
func writeQuotedRequest(sb *strings.Builder, heading, request string, mode forgeconfig.QuoteMode) {
	request = strings.TrimSpace(request)
	if request == "" || mode == forgeconfig.QuoteOff {
		return
	}
	if mode == forgeconfig.QuoteFull || (mode != forgeconfig.QuoteCollapsed && !isLongRequest(request)) {
		writeSection(sb, heading, blockquote(request))
		return
	}
	fmt.Fprintf(sb, "\n\n<details>\n<summary>%s — %s</summary>\n\n%s\n\n</details>",
		html.EscapeString(heading),
		html.EscapeString(truncateRunes(firstLine(request), quoteTeaserRunes)),
		blockquote(request))
}

// isLongRequest reports whether a request is past the point where QuoteAuto
// folds it away.
func isLongRequest(request string) bool {
	return strings.Count(request, "\n")+1 > quoteAutoMaxLines ||
		utf8.RuneCountInString(request) > quoteAutoMaxRunes
}

// blockquote prefixes every line so the request reads as the quoted input it
// is. It also contains the markup: a request carrying its own headings would
// otherwise land as sections of the comment.
func blockquote(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if line = strings.TrimRight(line, " \t"); line == "" {
			// A bare ">" keeps a blank line inside the quote rather than
			// ending it, which is what splits one request into two blocks.
			lines[i] = ">"
			continue
		}
		lines[i] = "> " + line
	}
	return strings.Join(lines, "\n")
}

// truncateRunes cuts s to at most limit runes, marking what it dropped.
func truncateRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}

// writeWorklog appends the collapsible work-log section, or nothing when the
// section is turned off or there is no log to show. Suppressing it only keeps
// it off the comment: every entry is also emitted as a session event, so the
// durable history a client reads is unaffected.
func writeWorklog(sb *strings.Builder, includeWorklog bool, entries []worklogEntry) {
	if !includeWorklog || len(entries) == 0 {
		return
	}
	sb.WriteString("\n\n<details>\n<summary>Work log</summary>\n\n")
	for _, e := range entries {
		switch e.kind {
		case worklogText:
			sb.WriteString("- ")
			sb.WriteString(firstLine(e.text))
			sb.WriteString("\n")
		case worklogToolUse:
			sb.WriteString("- Tool: ")
			sb.WriteString(e.toolID)
			if e.args != "" {
				sb.WriteString(" ")
				sb.WriteString(e.args)
			}
			sb.WriteString("\n")
		case worklogToolError:
			sb.WriteString("- Tool failed: ")
			sb.WriteString(e.toolID)
			if e.text != "" {
				sb.WriteString(" — ")
				sb.WriteString(e.text)
			}
			sb.WriteString("\n")
		}
	}
	sb.WriteString("\n</details>")
}

// writeCostSection appends the "## Cost" block when cost reporting is enabled
// and any spend was recorded.
func writeCostSection(sb *strings.Builder, includeCost bool, report cost.Report) {
	if !includeCost || (report.InputTokens == 0 && report.OutputTokens == 0 && report.TotalUSD == 0) {
		return
	}
	sb.WriteString("\n\n")
	sb.WriteString(formatCostSection(report))
}

// formatCostSection renders the per-job LLM spend as a "## Cost" markdown
// block: a totals line plus a per-model table.
func formatCostSection(report cost.Report) string {
	var sb strings.Builder
	sb.WriteString("## Cost\n\n")
	fmt.Fprintf(&sb, "Total: $%.4f — %d input / %d output / %d cached tokens\n",
		report.TotalUSD, report.InputTokens, report.OutputTokens, report.CachedTokens)
	if len(report.PerModel) > 0 {
		ids := make([]string, 0, len(report.PerModel))
		for id := range report.PerModel {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		sb.WriteString("\n| Model | Input | Output | Cached | USD |\n")
		sb.WriteString("|-------|------:|-------:|-------:|----:|\n")
		for _, id := range ids {
			m := report.PerModel[id]
			fmt.Fprintf(&sb, "| %s | %d | %d | %d | $%.4f |\n",
				m.ModelID, m.InputTokens, m.OutputTokens, m.CachedTokens, m.TotalUSD)
		}
	}
	return sb.String()
}

// Sandbox represents a running sandbox environment that runJob interacts with.
type Sandbox interface {
	GetRunner() sandbox.RunnerProxy
	GetShellSessionID() string
	GetWorkingDir() string
	RunSetup(ctx context.Context, cfg *projconfig.Config, onDone sandbox.OnStepDone, onOutput sandbox.OnOutput) (*sandbox.SetupResult, error)
	RunValidation(ctx context.Context, cfg *projconfig.Config, changedFiles []string, judge sandbox.PromptJudge, onDone sandbox.OnStepDone, onOutput sandbox.OnOutput) (*sandbox.ValidationResult, error)
	ChangedFiles(ctx context.Context) ([]string, error)
	// GetBaseCommit returns the revision change detection measures against.
	GetBaseCommit() string
	SaveCache(ctx context.Context) error
	Close()
}

// SandboxFactory creates a Sandbox from the given options.
type SandboxFactory func(ctx context.Context, opts sandbox.Opts) (Sandbox, error)

// defaultSandboxFactory starts a real sandbox and returns it (satisfies Sandbox
// via the getter methods on *sandbox.Session).
func defaultSandboxFactory(ctx context.Context, opts sandbox.Opts) (Sandbox, error) {
	return sandbox.Start(ctx, opts)
}

type Service struct {
	provider         vm.Provider
	registry         *dispatch.Registry
	bridgeHandler    *dispatch.Handler
	createOpts       vm.CreateOpts
	projectStore     project.Store
	credentialStore  credential.Store
	secretStore      secret.Store
	forgeConfigStore forgeconfig.Store
	forgeDefaults    forgeconfig.DefaultsStore // optional; nil means built-in fallbacks only
	forgeTypes       map[string]forge.Forge    // type registry ("github" -> impl)
	sessionMgr       session.Manager
	agent            agent.Agent
	transferer       transfer.Transferer
	workspaceDir     string                 // VM workspace path; defaults to "/home/kvarn/workspace"
	cacheProvider    cache.Provider         // optional cache provider
	cacheQuota       cache.Quota            // LRU sweep limits; zero fields = unbounded
	cacheNamespace   string                 // cache namespace; "" is the shared pool
	repoMirror       *mirror.Store          // optional; nil clones straight from the forge
	repoPolicy       RepoPolicy             // mirror maintenance knobs; zero fields disable each
	sandboxFactory   SandboxFactory         // optional; nil uses defaultSandboxFactory
	defaultsStore    modelcfg.DefaultsStore // optional; nil means built-in fallbacks only
	pricingManager   *llms.PricingManager   // optional; nil disables USD computation
	apiKeyStore      apikey.Store           // API keys for request authentication
	authEnabled      bool                   // when true, project-scoped RPCs require an authorized key
	scheduler        *scheduler.Scheduler   // resource admission; never nil (defaults to unbounded)
	staging          *staging               // bounds concurrent clones; nil is unbounded
	tenantLimits     TenantLimitDefaults    // host-wide per-project/per-key caps; zero means uncapped
	meter            metric.Meter           // never nil; no-op when metrics disabled
	instruments      *metrics.Instruments   // optional; nil-safe at all call sites

	// Job lifecycle. shutdownCtx is the parent of every runJob root context;
	// Shutdown cancels it to wind down in-flight jobs and waits on jobsWG so
	// each Sandbox.Close gets a chance to tear its VM down via the bounded
	// stop path.
	jobsWG         sync.WaitGroup
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc

	// running maps a session ID to its in-flight run. An entry exists from
	// before the job goroutine is spawned until after it has written the
	// session's terminal state, so a cancel arriving at any point in between
	// finds the job. It is also the dispatcher's census of the in-memory
	// pipeline — how much room is left, and who is holding it.
	runningMu sync.Mutex
	running   map[string]runningJob

	// deliveries owns every run's delivery to the forge once the run has
	// prepared it, including the ones that wait out a forge outage after their
	// run has ended. See deliveryworker.go.
	deliveries *deliveryWorker

	// dispatcher moves work from the durable backlog into that pipeline. It is
	// always present and its loop is started by the constructor: a service
	// whose submissions only reach a table nothing drains cannot run a job at
	// all, so this is not something a caller should be able to forget to wire.
	dispatcher *dispatcher

	// continuationMu serializes the per-PR single-flight check with the session
	// creation that follows it, so two concurrent submissions against the same
	// pull request cannot both find it idle.
	continuationMu sync.Mutex

	// drain is the host's admission stance: whether the dispatcher may move
	// work out of the backlog. See drain.go.
	drainMu sync.Mutex
	drain   drainStatus

	// previews owns preview environments: the durable records, the VMs they
	// boot into, and the policy around both. Never nil; a service without a
	// preview store reports previews as disabled. See preview.go.
	previews *previewManager
	// visits guards the resumes that visits to chat previews ask for. See
	// previewvisit.go.
	visits *chatVisitResumer
	// previewSandboxFactory creates the sandbox a preview runs in; nil uses
	// defaultPreviewSandboxFactory.
	previewSandboxFactory PreviewSandboxFactory
	// previewSnapshots keeps the state stopped previews left behind; nil means
	// previews here hold nothing between boots.
	previewSnapshots snapshot.Store

	// interactive is the policy for interactive sessions that wait for
	// their user. See interactive_policy.go.
	interactive InteractivePolicy
	// reattach takes over a VM resumed after a restart; nil uses
	// sandbox.Reattach.
	reattach SandboxReattacher
	// restoreMu makes the restore of a session's run from the store happen
	// once.
	restoreMu sync.Mutex
	// budgetMu orders the budget raises of interactive sessions with each
	// other and with a run that reads the raised total as it starts.
	budgetMu sync.Mutex
	// claimMu makes the dispatcher's claim of a backlog entry and the
	// registration of its run one step for a cancel or a close: the cancel
	// sees the entry still pending, or the run registered, never the gap
	// between the two. SetDrain changes the stance under it too, so a claim
	// comes before the drain, where the drain finds its run, or not at all.
	claimMu sync.Mutex
	// claimHook, when set, runs between a claim and the registration of its
	// run. Tests use it to hold the dispatcher in that gap.
	claimHook func(sessionID string)
	// guestGit is the operator's [guest_git] section. The trust options in it
	// are resolved per chat against the chat's project (trust.ResolveGuestGit).
	guestGit orchcfg.GuestGit
	// pressure is what waits for capacity an idle session could give back.
	pressure pressureState
	// diffWatch holds the shared diff trackers of WatchSessionDiff.
	diffWatch diffWatchers
}

// previewSnapshotID resolves where a preview's state is kept, which needs the
// project's repository URL and therefore the project store.
func (s *Service) previewSnapshotID(ctx context.Context, p *preview.Preview) (snapshot.ID, error) {
	if s.projectStore == nil {
		return snapshot.ID{}, errors.New("no project store")
	}
	proj, err := s.projectStore.Get(ctx, p.Project)
	if err != nil {
		return snapshot.ID{}, fmt.Errorf("load project %q: %w", p.Project, err)
	}
	return previewSnapshotID(proj.RepoURL, p.Ref), nil
}

type ServiceOpts struct {
	// JobsDir holds the clones of running jobs and of deliveries that wait for
	// another attempt. It has to survive a restart for a waiting delivery to
	// resume. Empty uses a new temporary directory.
	JobsDir string
	// DeliveryRetryWindow is how long a delivery keeps retrying a transient
	// failure. Zero uses DefaultDeliveryRetryWindow.
	DeliveryRetryWindow time.Duration
	// AbandonedBranchRetention is how long a branch that a delivery left on
	// the forge without a pull request stays there before it is deleted.
	// Zero turns the deletion off.
	AbandonedBranchRetention time.Duration

	Provider            vm.Provider
	CreateOpts          vm.CreateOpts
	ProjectStore        project.Store
	CredentialStore     credential.Store
	SecretStore         secret.Store
	ForgeConfigStore    forgeconfig.Store
	ForgeDefaultsStore  forgeconfig.DefaultsStore // optional; nil means built-in fallbacks only
	ForgeTypes          map[string]forge.Forge
	SessionMgr          session.Manager
	Agent               agent.Agent
	Transferer          transfer.Transferer
	WorkspaceDir        string                 // VM workspace path; defaults to "/home/kvarn/workspace"
	CacheProvider       cache.Provider         // optional cache provider
	CacheQuota          cache.Quota            // LRU sweep limits; zero fields = unbounded
	Namespace           string                 // cache namespace; "" is the shared pool
	RepoMirror          *mirror.Store          // optional; nil clones straight from the forge
	RepoPolicy          RepoPolicy             // mirror maintenance knobs; ignored when RepoMirror is nil
	SandboxFactory      SandboxFactory         // optional; nil uses defaultSandboxFactory
	DefaultsStore       modelcfg.DefaultsStore // optional; nil means no user defaults (built-ins only)
	PricingManager      *llms.PricingManager   // optional; nil disables USD computation
	APIKeyStore         apikey.Store           // API keys for request authentication
	AuthEnabled         bool                   // when true, project-scoped RPCs require an authorized key
	Scheduler           *scheduler.Scheduler   // optional; nil means unbounded (no admission control)
	MaxConcurrentClones int                    // optional; 0 means unbounded
	TenantLimits        TenantLimitDefaults    // host-wide per-project/per-key caps a project or key overrides
	Meter               metric.Meter           // optional; nil uses an otel no-op meter
	Instruments         *metrics.Instruments   // optional; nil disables job/auth/scheduler instrumentation
	Dispatch            DispatchPolicy         // backlog dispatch bounds; zero value dispatches everything immediately

	// PreviewStore persists preview environments; nil disables previews.
	PreviewStore preview.Store
	// PreviewPolicy is the resolved [preview] configuration; a zero Domain
	// disables previews.
	PreviewPolicy PreviewPolicy
	// PreviewSandboxFactory creates the sandbox a preview runs in; nil boots a
	// real one.
	PreviewSandboxFactory PreviewSandboxFactory
	// PreviewSnapshots keeps the state stopped previews left behind; nil means
	// previews here hold nothing between boots.
	PreviewSnapshots snapshot.Store

	// Interactive is the policy for interactive sessions that wait for their
	// user: when they are suspended and where their snapshots go.
	Interactive InteractivePolicy
	// SandboxReattacher takes over a VM that an earlier process suspended;
	// nil uses sandbox.Reattach.
	SandboxReattacher SandboxReattacher
	// GuestGit is the [guest_git] section of orchestrator.toml: the host
	// layer of the trust options for the git work of a chat's guest, and the
	// export limit.
	GuestGit orchcfg.GuestGit
}

func NewService(p vm.Provider, createOpts vm.CreateOpts) *Service {
	reg := dispatch.NewRegistry()
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	s := &Service{
		provider:       p,
		registry:       reg,
		bridgeHandler:  dispatch.NewHandler(reg),
		createOpts:     createOpts,
		scheduler:      scheduler.NewUnbounded(),
		meter:          otelnoop.NewMeterProvider().Meter("kvarn"),
		shutdownCtx:    shutdownCtx,
		shutdownCancel: shutdownCancel,
		running:        make(map[string]runningJob),
	}
	s.previews = newPreviewManager(nil, PreviewPolicy{}, s.bootPreview)
	s.previews.auto = newAutoStarter(s.resolvePreviewHost, s.previews.now)
	s.previews.prState = s.previewPRState
	s.previews.snapshotIDs = s.previewSnapshotID
	s.visits = newChatVisitResumer(time.Now)
	s.startDeliveries("", 0)
	s.interactive.SnapshotDir = filepath.Join(s.deliveries.dir, "snapshots")
	s.startDispatcher(DispatchPolicy{})
	s.startInteractivePolicy()
	return s
}

func NewServiceWithOpts(opts ServiceOpts) *Service {
	wsDir := opts.WorkspaceDir
	if wsDir == "" {
		wsDir = "/home/kvarn/workspace"
	}
	sched := opts.Scheduler
	if sched == nil {
		sched = scheduler.NewUnbounded()
	}
	meter := opts.Meter
	if meter == nil {
		meter = otelnoop.NewMeterProvider().Meter("kvarn")
	}
	reg := dispatch.NewRegistry()
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	s := &Service{
		provider:              opts.Provider,
		registry:              reg,
		bridgeHandler:         dispatch.NewHandler(reg),
		createOpts:            opts.CreateOpts,
		projectStore:          opts.ProjectStore,
		credentialStore:       opts.CredentialStore,
		secretStore:           opts.SecretStore,
		forgeConfigStore:      opts.ForgeConfigStore,
		forgeDefaults:         opts.ForgeDefaultsStore,
		forgeTypes:            opts.ForgeTypes,
		sessionMgr:            opts.SessionMgr,
		agent:                 opts.Agent,
		transferer:            opts.Transferer,
		workspaceDir:          wsDir,
		cacheProvider:         opts.CacheProvider,
		cacheQuota:            opts.CacheQuota,
		cacheNamespace:        opts.Namespace,
		repoMirror:            opts.RepoMirror,
		repoPolicy:            opts.RepoPolicy,
		sandboxFactory:        opts.SandboxFactory,
		defaultsStore:         opts.DefaultsStore,
		pricingManager:        opts.PricingManager,
		apiKeyStore:           opts.APIKeyStore,
		authEnabled:           opts.AuthEnabled,
		scheduler:             sched,
		staging:               newStaging(opts.MaxConcurrentClones),
		tenantLimits:          opts.TenantLimits,
		meter:                 meter,
		instruments:           opts.Instruments,
		shutdownCtx:           shutdownCtx,
		shutdownCancel:        shutdownCancel,
		running:               make(map[string]runningJob),
		previewSandboxFactory: opts.PreviewSandboxFactory,
		previewSnapshots:      opts.PreviewSnapshots,
	}
	s.previews = newPreviewManager(opts.PreviewStore, opts.PreviewPolicy, s.bootPreview)
	s.previews.auto = newAutoStarter(s.resolvePreviewHost, s.previews.now)
	s.previews.prState = s.previewPRState
	s.previews.snapshots = opts.PreviewSnapshots
	s.previews.snapshotIDs = s.previewSnapshotID
	s.visits = newChatVisitResumer(time.Now)
	s.startDeliveries(opts.JobsDir, opts.DeliveryRetryWindow)
	s.interactive = opts.Interactive
	if s.interactive.SnapshotDir == "" {
		s.interactive.SnapshotDir = filepath.Join(s.deliveries.dir, "snapshots")
	}
	s.reattach = opts.SandboxReattacher
	s.guestGit = opts.GuestGit
	s.startDispatcher(opts.Dispatch)
	s.startInteractivePolicy()
	s.startBranchSweep(opts.AbandonedBranchRetention)
	go s.answerPendingChats(s.shutdownCtx)
	return s
}

// startDeliveries builds the delivery worker and resumes the deliveries a
// previous process left stored. It runs before the dispatcher starts, so a
// delivery is owned again before anything new can run.
func (s *Service) startDeliveries(dir string, window time.Duration) {
	w, err := newDeliveryWorker(s, dir, window)
	if err != nil && dir != "" {
		// A delivery still works from a temporary directory; it only cannot
		// resume after a restart. That is better than refusing every job.
		slog.Error("jobs directory unusable; using a temporary one", "dir", dir, "error", err)
		w, err = newDeliveryWorker(s, "", window)
	}
	if err != nil {
		panic(fmt.Sprintf("orchestrator: create jobs directory: %v", err))
	}
	s.deliveries = w
	w.resume()
}

// startDispatcher builds the backlog dispatcher and starts its loop on the
// service's shutdown context, so draining the service also stops new work being
// pulled out of the backlog.
func (s *Service) startDispatcher(policy DispatchPolicy) {
	s.dispatcher = newDispatcher(s, policy)
	s.dispatcher.start(s.shutdownCtx)
}

// dispatchedCount is how many runs occupy the in-memory pipeline.
func (s *Service) dispatchedCount() int {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	n := 0
	for _, job := range s.running {
		if job.countsAsDispatched() {
			n++
		}
	}
	return n
}

// dispatchedPerProject counts in-flight runs by project, for the dispatcher's
// per-project share of the pipeline.
func (s *Service) dispatchedPerProject() map[string]int {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	out := make(map[string]int, len(s.running))
	for _, job := range s.running {
		if job.countsAsDispatched() {
			out[job.project]++
		}
	}
	return out
}

// Shutdown signals every in-flight runJob to wind down and waits for them to
// return, bounded by ctx. The per-job `defer sandbox.Close()` chains run the
// bounded VM-stop path so VMs are torn down rather than orphaned. Callers
// typically pass a context with a deadline (see shutdownTimeout in run).
func (s *Service) Shutdown(ctx context.Context) {
	// Draining first is what keeps the teardown window from starting work it is
	// about to kill: the dispatcher can otherwise claim a backlog entry while
	// jobs are winding down, and that job would be failed seconds later having
	// spent an attempt. An operator who wants running jobs to *finish* drains
	// ahead of the signal and waits; this only stops the bleeding.
	s.setDrain(true, "orchestrator shutting down")

	// Interactive sessions are saved while their VMs still run, so each
	// resumes from a memory snapshot in the next process.
	suspendCtx, cancelSuspend := shutdownSuspendBudget(ctx)
	s.suspendForShutdown(suspendCtx)
	cancelSuspend()

	// Previews hold VMs that nothing is waiting on, and their networks live in
	// this process. Stopping them before cancelling is what keeps them from
	// outliving the netstack they are reachable through.
	s.previews.Shutdown(ctx)

	s.shutdownCancel()

	done := make(chan struct{})
	go func() {
		s.jobsWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		slog.Info("all jobs drained")
	case <-ctx.Done():
		slog.Warn("shutdown deadline reached; some jobs may still be running")
	}

	// A delivery that waits for its next attempt stays stored and resumes in
	// the next process. Waiting for its goroutine is what keeps it from writing
	// to a session store the caller is about to close.
	s.deliveries.wait(ctx)
}

// checkBacklogDepth refuses a submission the durable backlog cannot take. This
// is the only place a submission is turned away for depth: the in-memory queue
// behind it is fed by the dispatcher, which never pushes more into it than it
// holds, so its own bound is a guard rather than a limit callers meet.
//
// A backlog entry costs a row, which is why its bound can be set orders of
// magnitude above the pipeline's and why reaching it means something has gone
// badly wrong rather than that the host is merely busy.
func (s *Service) checkBacklogDepth(ctx context.Context, project string) error {
	maxBacklog := s.dispatcher.backlogBound()
	if maxBacklog <= 0 {
		return nil
	}
	depth, err := s.sessionMgr.CountPending(ctx)
	if err != nil {
		// A store that cannot be counted will not take the session either;
		// let the create call report the real problem.
		slog.WarnContext(ctx, "could not measure backlog depth", "error", err)
		return nil
	}
	if depth < maxBacklog {
		return nil
	}
	s.instruments.RecordAdmissionDenied(ctx, project, "backlog_full")
	return connect.NewError(connect.CodeResourceExhausted, errBacklogFull.Error()).WithCause(errBacklogFull)
}

// callerKeyID returns the API key behind ctx, or "" when auth is disabled and
// no identity was injected. Unauthenticated jobs share the empty key, which is
// the honest reading: without auth there is no caller to tell apart.
func callerKeyID(ctx context.Context) string {
	if id, ok := auth.IdentityFrom(ctx); ok {
		return id.KeyID
	}
	return ""
}

// authorizeProject enforces that the authenticated caller is allowed to act on
// the given project. It is a no-op when auth is disabled (local dev). When auth
// is enabled the interceptor has already injected an Identity; a missing one is
// treated as unauthenticated, and a project the key does not cover is denied.
func (s *Service) authorizeProject(ctx context.Context, project, procedure string) error {
	if !s.authEnabled {
		return nil
	}
	id, ok := auth.IdentityFrom(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, "missing identity")
	}
	if !id.AllowsProject(project) {
		slog.LogAttrs(ctx, slog.LevelWarn, "api_key_authz_denied",
			slog.Bool("audit", true),
			slog.String("key_name", id.KeyName),
			slog.String("key_id", id.KeyID),
			slog.String("project", project),
			slog.String("method", procedure),
		)
		return connect.Errorf(connect.CodePermissionDenied,
			"key %q not allowed for project %q", id.KeyName, project)
	}
	return nil
}

// callerIsWildcard reports whether the caller's project scope is unbounded, so
// a request that names no project reaches the whole host rather than the
// caller's own corner of it. With auth disabled every caller is unbounded,
// since there is no scope to bound them by.
func (s *Service) callerIsWildcard(ctx context.Context) bool {
	if !s.authEnabled {
		return true
	}
	id, ok := auth.IdentityFrom(ctx)
	return ok && id.IsWildcard()
}

// authorizeHost enforces that the caller may act on the orchestrator itself
// rather than on one project. It is the check for requests that have no project
// to scope them to, and it is deliberately not satisfied by the project
// wildcard: `*` says a key may reach every project, which is what a CI bot
// needs, and says nothing about whether it speaks for the host.
//
// Like authorizeProject it is a no-op with auth disabled, so --no-auth stays
// one flag that opens everything rather than two half-open doors.
func (s *Service) authorizeHost(ctx context.Context, procedure string) error {
	if !s.authEnabled {
		return nil
	}
	id, ok := auth.IdentityFrom(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, "missing identity")
	}
	if !id.Allows(apikey.CapabilityHost) {
		slog.LogAttrs(ctx, slog.LevelWarn, "capability_denied",
			slog.Bool("audit", true),
			slog.String("auth_source", id.Source),
			slog.String("key_name", id.KeyName),
			slog.String("key_id", id.KeyID),
			slog.String("peer", id.Peer),
			slog.String("capability", string(apikey.CapabilityHost)),
			slog.String("method", procedure),
		)
		return connect.Errorf(connect.CodePermissionDenied,
			"%q lacks the %q capability, which this request needs because it acts on the orchestrator rather than on a project",
			id.KeyName, apikey.CapabilityHost)
	}
	return nil
}

// startJobParams is one submission, of either kind. It is the shared body of
// StartJob and of a retry that resubmits the same work.
type startJobParams struct {
	project string
	prompt  string
	// branch and prRef are the two starting points, and at most one is set.
	// branch clones and opens a pull request; prRef continues the pull request
	// it names. Both empty starts from the project's default branch.
	branch string
	prRef  string
	mode   string
	// modeSpec is a mode definition supplied with the request, for a run whose
	// shape the repository does not define. Nil for a submission that named a
	// mode instead of defining one.
	modeSpec *coding.Spec
	// idempotencyKey, when set, makes the submission replayable: a second
	// request carrying it returns the session the first one created. Empty for a
	// caller that did not ask for the guarantee.
	idempotencyKey string
	// metadata is the caller's own annotations on the submission, stored with
	// the session and never interpreted here. Nil when none were sent.
	metadata map[string]string
	// validation is the validation steps the submission adds to the project's
	// own. Nil when it adds none.
	validation *projconfig.Validation
	// validationJSON is validation as it is stored on the session. startJob
	// sets it from validation, so both arms store and compare the same text.
	validationJSON string
	// attachments are the files the submission carries. startJob replaces
	// them with the checked form from attachment.Prepare, so both arms store
	// and compare the resolved media types.
	attachments []attachment.File
	// interactive asks for a chat session instead of a one-shot run: the
	// prompt is the first turn, and nothing is delivered until the user
	// submits.
	interactive bool
	// preview is what a chat submission asked for its preview.
	preview session.PreviewChoice
	// procedure names the RPC on whose behalf the submission is authorized, for
	// the audit log that records a denial.
	procedure string
}

// continues reports whether the submission names a pull request to work on
// rather than a branch to start from.
func (p startJobParams) continues() bool { return p.prRef != "" }

// maxIdempotencyKeyLen bounds a caller-supplied key. It is generous for the
// UUIDs and request ids callers actually use, and stops an unbounded string
// from being written to every session row.
const maxIdempotencyKeyLen = 255

// submissionResult is one accepted submission. Duplicate is true when the
// request matched an existing idempotency key, so the session it names was
// created by an earlier request and no new run was started.
type submissionResult struct {
	session   *session.Session
	duplicate bool
}

// startJob admits one submission of either kind. Everything a submission needs
// regardless of where it starts is settled here — who may submit it, which mode
// it runs in, which project it belongs to — and the starting point then decides
// which arm accepts it.
//
// The two arms differ in how much they check up front, and deliberately so. A
// fresh job resolves nothing beyond its branch, because the dispatcher reads
// the project, the forge and the credentials as they are when the run actually
// starts. A continuation has to read its pull request now, because a reference
// that names nothing is a bad request and should be answered as one rather than
// become a session that fails minutes later.
func (s *Service) startJob(ctx context.Context, p startJobParams) (*submissionResult, error) {
	if err := s.authorizeProject(ctx, p.project, p.procedure); err != nil {
		return nil, err
	}

	if s.projectStore == nil || s.sessionMgr == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "project-aware jobs not configured")
	}

	if strings.TrimSpace(p.prompt) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "prompt is required")
	}
	if p.interactive {
		if _, ok := s.agent.(agent.InteractiveAgent); !ok {
			return nil, connect.NewError(connect.CodeUnimplemented, "the configured agent cannot hold interactive sessions")
		}
	}
	if p.preview != session.PreviewDefault && !p.interactive {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			"interactive_preview applies to interactive sessions only")
	}
	if len(p.idempotencyKey) > maxIdempotencyKeyLen {
		return nil, connect.Errorf(connect.CodeInvalidArgument,
			"idempotency key is %d bytes; the limit is %d", len(p.idempotencyKey), maxIdempotencyKeyLen)
	}
	if err := validateMetadata(p.metadata); err != nil {
		return nil, invalidArgument(err)
	}
	attachments, err := attachment.Prepare(p.attachments)
	if err != nil {
		return nil, invalidArgument(err)
	}
	p.attachments = attachments
	if err := s.checkPromptAttachments(ctx, attachments, p.interactive); err != nil {
		return nil, err
	}

	// The mode is checked here but not necessarily settled: a project defines
	// its own modes in its kvarn.yml, which is not readable until the run's
	// clone. What can be checked without the repository is, and the rest
	// travels with the job. See mode.go.
	choice, err := resolveSubmittedMode(p)
	if err != nil {
		return nil, invalidArgument(err)
	}
	if err := checkModeFeasible(choice.resolved, p.continues(), p.interactive); err != nil {
		return nil, invalidArgument(err)
	}

	specJSON, err := choice.specJSON()
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	p.validationJSON, err = encodeValidation(p.validation)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}

	log := reqid.LoggerFrom(ctx).With("project", p.project, "mode", choice.name)
	if len(p.metadata) > 0 {
		// The annotations join the job's log line for the same reason they are
		// stored: an operator asking which jobs a given upstream request produced
		// usually asks it of the logs first. Bounded by validateMetadata.
		attrs := make([]any, 0, len(p.metadata))
		for _, k := range slices.Sorted(maps.Keys(p.metadata)) {
			attrs = append(attrs, slog.String(k, p.metadata[k]))
		}
		log = log.With(slog.Group("metadata", attrs...))
	}

	if p.continues() {
		// The pull request arm's own fast path, before the forge round trips
		// its checks need: a replay spelled the way the first request spelled it
		// settles here. Anything else — no key, no match yet, or a reference the
		// forge would canonicalise differently — falls through to the
		// authoritative check, which compares against the resolved ref.
		if p.idempotencyKey != "" {
			claimed, err := s.findClaimedSession(ctx, p.project, p.idempotencyKey)
			if err != nil {
				return nil, err
			}
			if claimed != nil && sameSubmission(claimed, p, choice.name, specJSON, p.prRef, claimed.PRRef) == nil {
				log.Info("idempotent replay", "session_id", claimed.ID)
				return &submissionResult{session: claimed, duplicate: true}, nil
			}
		}
	}

	proj, err := s.projectStore.Get(ctx, p.project)
	if err != nil {
		log.Error("project not found", "error", err)
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("project %q: %w", p.project, err).Error())
	}

	log.Info("resolved project", "repo", proj.RepoURL, "forge", proj.Forge)

	if err := s.checkPreviewRequest(proj, p.preview); err != nil {
		return nil, err
	}

	if p.continues() {
		return s.startContinuation(ctx, p, proj, choice, specJSON, log)
	}
	return s.startFresh(ctx, p, proj, choice, specJSON, log)
}

// startFresh admits a submission that starts from a branch: clone it, and open
// a pull request against it when the run produces changes.
func (s *Service) startFresh(
	ctx context.Context,
	p startJobParams,
	proj *project.Project,
	choice modeChoice,
	specJSON string,
	log *slog.Logger,
) (*submissionResult, error) {
	branch := p.branch
	if branch == "" {
		branch = proj.DefaultBranch
	}

	log.Info("starting job", "branch", branch)

	// The key is resolved against the store before anything else is spent on the
	// request, so the common retry — the client that saw a timeout and sent the
	// same submission again — costs a lookup and does not touch the backlog
	// limit. The branch compared here is the resolved one: a caller that omitted
	// it and one that named the project default sent the same job.
	replay := func(claimed *session.Session) (*submissionResult, error) {
		if err := sameSubmission(claimed, p, choice.name, specJSON, branch, claimed.BaseBranch); err != nil {
			return nil, err
		}
		log.Info("idempotent replay", "session_id", claimed.ID)
		return &submissionResult{session: claimed, duplicate: true}, nil
	}
	if p.idempotencyKey != "" {
		claimed, err := s.findClaimedSession(ctx, p.project, p.idempotencyKey)
		if err != nil {
			return nil, err
		}
		if claimed != nil {
			return replay(claimed)
		}
	}

	if err := s.checkBacklogDepth(ctx, p.project); err != nil {
		return nil, err
	}

	// The session is the durable record that the job exists, so writing it is
	// what accepts the submission: once this returns, the run happens even if
	// the orchestrator dies on the next instruction.
	sess, err := s.sessionMgr.Create(ctx, session.CreateParams{
		ProjectName:    p.project,
		Prompt:         p.prompt,
		Mode:           choice.name,
		ModeSpecJSON:   specJSON,
		ValidationJSON: p.validationJSON,
		BaseBranch:     branch,
		KeyID:          callerKeyID(ctx),
		Priority:       jobPriority(proj, choice.name),
		IdempotencyKey: p.idempotencyKey,
		Metadata:       p.metadata,
		Attachments:    p.attachments,
		Interactive:    p.interactive,
		PreviewRequest: p.preview,
	})
	// Two copies of one retried request can both get past the lookup above; the
	// store's uniqueness constraint is what decides between them, and the loser
	// answers with the session the winner created rather than with an error.
	if errors.Is(err, session.ErrIdempotencyConflict) {
		claimed, findErr := s.findClaimedSession(ctx, p.project, p.idempotencyKey)
		if findErr != nil {
			return nil, findErr
		}
		if claimed == nil {
			return nil, connect.NewError(connect.CodeInternal, "idempotency key claimed by a session that cannot be read back")
		}
		return replay(claimed)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create session: %w", err).Error())
	}

	log.Info("job queued", "session_id", sess.ID, "branch", branch)
	s.dispatcher.poke()

	return &submissionResult{session: sess}, nil
}

// findClaimedSession resolves an idempotency key to the session already holding
// it, or nil when the key is unclaimed. It exists so both arms report a store
// failure the same way.
func (s *Service) findClaimedSession(ctx context.Context, project, key string) (*session.Session, error) {
	claimed, err := s.sessionMgr.FindByIdempotencyKey(ctx, project, key)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("look up idempotency key: %w", err).Error())
	}
	return claimed, nil
}

// sameSubmission checks that a replayed idempotency key describes the work it
// originally claimed. A key reused with different content is a client bug — two
// distinct submissions sharing one key — and silently returning the first one
// would drop the second without anyone noticing.
//
// startFrom is where the run begins: the branch a fresh job clones, or the pull
// request a continuation works on. claimedStartFrom is that same thing read off
// the claimed session, which is why the caller supplies both.
//
// modeSpecJSON is compared alongside the mode name because an inline definition
// is part of what was submitted: two requests naming the same inline mode but
// defining it differently are two different jobs, and collapsing them into one
// would silently drop the second. The validation steps a submission added are
// compared for the same reason: they decide when the run is done, and so are
// the attachments, by digest: a different file is a different job.
//
// Metadata is deliberately not compared. It annotates the work rather than
// describing it, and a caller that regenerates a trace id between two sends of
// one retried request has still sent that request once. The first submission's
// annotations are the ones kept, and the duplicate flag on the response is what
// tells the caller its second send changed nothing.
func sameSubmission(claimed *session.Session, p startJobParams, mode, modeSpecJSON, startFrom, claimedStartFrom string) error {
	if claimed.Prompt == p.prompt && claimed.Mode == mode &&
		claimed.ModeSpecJSON == modeSpecJSON && claimed.ValidationJSON == p.validationJSON &&
		claimedStartFrom == startFrom && sameAttachments(claimed.Attachments, p.attachments) &&
		claimed.Interactive == p.interactive && claimed.PreviewRequest == p.preview {
		return nil
	}
	return connect.Errorf(connect.CodeAlreadyExists,
		"idempotency key already used by session %s for a different submission", claimed.ID)
}

func (s *Service) StartJob(ctx context.Context, msg *v1.StartJobRequest) (*v1.StartJobResponse, error) {
	validation, err := validationFromProto(msg.GetValidation())
	if err != nil {
		return nil, invalidArgument(err)
	}
	attachments, err := attachmentsFromProto(msg.GetAttachments())
	if err != nil {
		return nil, invalidArgument(err)
	}
	p := startJobParams{
		project:        msg.Project,
		prompt:         msg.Prompt,
		mode:           msg.Mode,
		modeSpec:       modeSpecFromProto(msg.GetModeSpec()),
		idempotencyKey: msg.IdempotencyKey,
		metadata:       msg.GetMetadata(),
		validation:     validation,
		attachments:    attachments,
		interactive:    msg.Interactive,
		preview:        previewChoiceFromProto(msg.GetInteractivePreview()),
		procedure:      kvarnv1connect.OrchestratorServiceStartJobProcedure,
	}
	// An unset start_from is the project's default branch. A set-but-empty one
	// is refused rather than folded into that default: a caller that meant to
	// name a pull request and computed an empty reference would otherwise get a
	// fresh job and a second pull request, which is the outcome naming the pull
	// request was meant to avoid.
	switch from := msg.GetStartFrom().(type) {
	case *v1.StartJobRequest_Branch:
		p.branch = strings.TrimSpace(from.Branch)
	case *v1.StartJobRequest_PrRef:
		p.prRef = strings.TrimSpace(from.PrRef)
		if p.prRef == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				"pr_ref is empty; omit start_from to run from the project's default branch")
		}
	}

	res, err := s.startJob(ctx, p)
	if err != nil {
		return nil, err
	}

	return &v1.StartJobResponse{
		SessionId: res.session.ID,
		Duplicate: res.duplicate,
	}, nil
}

// prTarget identifies the pull request a continuation run pushes back to.
// HeadSHA is the tip observed when the run started; submission aborts if the
// branch has moved since.
type prTarget struct {
	ref        string
	headBranch string
	headSHA    string
	url        string
}

// jobSpec is everything runJob needs for one run. A nil pr means the fresh-job
// behavior: clone the base branch and open a new pull request. A non-nil pr
// means continuing on that PR's head branch.
type jobSpec struct {
	sessionID string
	// keyID is the API key that submitted the job, captured here because the
	// job's context is detached from the request's and so carries no identity.
	// Empty when auth is disabled.
	keyID string
	proj  *project.Project
	// modeName is what the submission asked for and modeSpec the definition it
	// supplied inline, if any. The runnable mode is resolved from these once the
	// repository has been cloned and its own `modes:` block read; see
	// resolveRunMode.
	modeName   string
	modeSpec   *coding.Spec
	baseBranch string
	// validation is the validation steps the submission added, run after the
	// ones the project's kvarn.yml declares. Nil when it added none.
	validation *projconfig.Validation
	// userPrompt is what the requester actually asked for, used for the PR
	// comment and as the last section of the agent's task message.
	userPrompt string
	// metadata is the submission's annotations, carried this far only so an
	// operator's comment header and body footer can name them. The agent never
	// sees it and nothing about the run depends on it.
	metadata map[string]string
	// attachments describe the files the submission carried. Their content is
	// read from the store just before the VM boots, so a job waiting in the
	// backlog holds no bytes in memory.
	attachments []session.Attachment
	// agentContext holds the pieces a context pack can be built from. Which of
	// them the agent actually sees is the mode's `context` axis, applied inside
	// the run.
	agentContext coding.ContextInput
	pr           *prTarget
	// interactive marks a chat session, which runs in runInteractive rather
	// than runJob.
	interactive bool
	// preview is the preview decision that the first boot of a chat stored.
	// A resume uses this decision and never makes a new one.
	preview chatPreviewDecision
}

// resolvedForge carries the forge wiring for a project: its config, the
// implementation, a credential source, and the expanded clone URL. impl and
// cfg are nil when the project has no forge configured, in which case cloneURL
// is the raw repo URL and plain git is used.
//
// creds is a source rather than a token because a job can outlive the
// credentials it started with; every operation resolves it afresh.
type resolvedForge struct {
	cfg      *forgeconfig.ForgeConfig
	impl     forge.Forge
	creds    scm.CredentialSource
	cloneURL string
}

// resolveForge loads the project's forge config, looks up the implementation,
// expands the clone URL, and resolves credentials.
func (s *Service) resolveForge(ctx context.Context, proj *project.Project) (*resolvedForge, error) {
	if proj.Forge == "" || s.forgeConfigStore == nil {
		// No forge configured — use plain git with the repo URL as-is.
		return &resolvedForge{cloneURL: proj.RepoURL}, nil
	}

	cfg, err := s.forgeConfigStore.Get(ctx, proj.Forge)
	if err != nil {
		return nil, fmt.Errorf("load forge config %q: %w", proj.Forge, err)
	}

	var impl forge.Forge
	if s.forgeTypes != nil {
		impl = s.forgeTypes[cfg.Type]
	}
	if impl == nil {
		return nil, fmt.Errorf("unknown forge type %q", cfg.Type)
	}

	cloneURL, err := impl.ResolveCloneURL(proj.RepoURL)
	if err != nil {
		return nil, fmt.Errorf("resolve clone URL: %w", err)
	}

	var creds scm.CredentialSource
	if cfg.Credential != "" && s.credentialStore != nil {
		cred, err := s.credentialStore.Get(ctx, cfg.Credential)
		if err != nil {
			return nil, fmt.Errorf("load credential %q: %w", cfg.Credential, err)
		}
		creds, err = impl.ResolveCredentials(ctx, cred.Config)
		if err != nil {
			return nil, fmt.Errorf("resolve credentials: %w", err)
		}
	}

	return &resolvedForge{cfg: cfg, impl: impl, creds: creds, cloneURL: cloneURL}, nil
}

// runJob executes one run. rootCtx and cancelJob come from beginJob, which
// registered the run for cancellation before this goroutine started; cancelJob
// is also handed to the cost tracker so a tripped budget stops the run the same
// way an operator does.
func (s *Service) runJob(rootCtx context.Context, cancelJob context.CancelCauseFunc, spec jobSpec) {
	defer s.jobsWG.Done()
	sessionID := spec.sessionID
	proj := spec.proj
	// The mode's name is all that is available until the repository is cloned;
	// the mode itself is resolved from it (and from the project's kvarn.yml)
	// after the clone, below.
	modeName := spec.modeName
	if modeName == "" {
		modeName = coding.ModeAuto.Name
	}
	var mode *coding.Mode
	defer s.endJob(sessionID)
	defer cancelJob(nil)
	// A run is no longer bounded by the request that submitted it — it may
	// start minutes later, after a restart, from a backlog row — so the session
	// ID rather than a request ID is what ties its log lines together.
	ctx := rootCtx
	// Writes that decide the session's final state have to outlive the job's
	// context. A cost-cap trip cancels rootCtx and shutdown cancels its parent,
	// so a Fail/Completed write made on ctx would never reach SQLite and the
	// session would sit non-terminal until the next restart's reconciliation
	// flipped it. Dropping only the cancellation keeps the request ID attached
	// for logging inside the session manager.
	termCtx := context.WithoutCancel(rootCtx)
	log := reqid.LoggerFrom(ctx).With("session_id", sessionID, "project", proj.Name, "mode", modeName)

	// The branch to clone and work on: a continuation run picks up the pull
	// request's head branch, a fresh run starts from the base branch.
	branch := spec.baseBranch
	if spec.pr != nil {
		branch = spec.pr.headBranch
		log = log.With("pr_ref", spec.pr.ref)
	}

	jobStart := time.Now()
	// handedOff records that the delivery continues after this run has ended,
	// so the session is not final yet and the delivery records its own end.
	handedOff := false
	defer func() {
		outcome := "success"
		// Inspect the persisted state rather than threading a flag through every
		// failure return; session.Fail has already moved it to StateFailed by
		// the time this defer runs.
		if final, err := s.sessionMgr.Get(termCtx, sessionID); err == nil {
			switch final.State {
			case session.StateCompleted:
				outcome = "success"
			case session.StateFailed:
				outcome = "failed"
			case session.StateCancelled:
				outcome = "cancelled"
			default:
				// Non-terminal here means the goroutine returned without
				// recording an outcome, which shutdown does to in-flight jobs,
				// or that its delivery is waiting to try again.
				outcome = "cancelled"
				if handedOff {
					outcome = "delivery_retrying"
				}
			}
		}
		s.instruments.RecordJobEnd(ctx, proj.Name, coding.MetricsModeLabel(modeName), outcome, time.Since(jobStart).Seconds())
	}()

	log.Info("job started", "repo", proj.RepoURL, "branch", branch)

	// Resolve cost limits for this (project, mode) pair. Built-in fallbacks
	// kick in when no user defaults or project overrides are configured, so
	// the tracker is always created with a sane MaxCostUSD.
	userDefaults := s.loadUserDefaults(ctx, log)
	costLimits := limits.Resolve(proj, userDefaults, modeName)
	tracker := cost.NewTracker(cost.TrackerOpts{
		Pricing: s.pricingManager,
		Limit:   cost.Limit{MaxUSD: costLimits.MaxCostUSD, WarnFraction: costLimits.WarnThreshold},
		Cancel:  cancelJob,
		OnWarning: func(report cost.Report) {
			log.Info("cost warning threshold crossed", "usd", report.TotalUSD, "limit_usd", costLimits.MaxCostUSD)
			s.sessionMgr.EmitEvent(ctx, sessionID, session.CostEvent{
				SessionID: sessionID,
				Kind:      session.CostUpdateWarning,
				Report:    report,
				Limit:     cost.Limit{MaxUSD: costLimits.MaxCostUSD, WarnFraction: costLimits.WarnThreshold},
			})
			s.sessionMgr.UpdateCost(ctx, sessionID, report)
		},
		OnOverBudget: func(report cost.Report) {
			log.Warn("cost limit exceeded; cancelling job", "usd", report.TotalUSD, "limit_usd", costLimits.MaxCostUSD)
			s.sessionMgr.EmitEvent(ctx, sessionID, session.CostEvent{
				SessionID: sessionID,
				Kind:      session.CostUpdateOverBudget,
				Report:    report,
				Limit:     cost.Limit{MaxUSD: costLimits.MaxCostUSD, WarnFraction: costLimits.WarnThreshold},
			})
			s.sessionMgr.UpdateCost(ctx, sessionID, report)
		},
	})

	// The clone is made in the jobs directory because a delivery that has to
	// wait for the forge keeps it, and moving it there is then a rename.
	cloneDir, err := s.deliveries.newCloneDir()
	if err != nil {
		log.Error("failed to create temp dir", "error", err)
		s.failRun(termCtx, rootCtx, sessionID, fmt.Errorf("create temp dir: %w", err))
		return
	}
	defer os.RemoveAll(cloneDir)

	// A run whose mode writes changes gets a git endpoint as the guest's
	// origin, and its agent commits its own work. prepareRun drops the
	// endpoint for a read-only mode.
	remote := s.newGitRemote(ctx, spec, cloneDir, func(context.Context) (string, error) {
		if spec.pr != nil {
			return spec.pr.headBranch, nil
		}
		return "", nil
	}, log)
	prep, err := s.prepareRun(ctx, spec, prepareOpts{
		cloneDir:           cloneDir,
		modeName:           modeName,
		userDefaults:       userDefaults,
		git:                remote,
		gitOnlyWhenWriting: true,
	}, log)
	if err != nil {
		s.failRun(termCtx, rootCtx, sessionID, err)
		return
	}
	defer prep.lease.Release()
	sess := prep.sandbox
	defer sess.Close()

	mode = prep.mode
	cfg := prep.cfg
	forgeImpl, creds, cloneURL := prep.fr.impl, prep.fr.creds, prep.fr.cloneURL
	promptAttachments := prep.promptAttachments
	agentPrompt := prep.agentPrompt
	prBehavior := prep.prBehavior
	rc := prep.rc

	// Hand off to agent.
	log.Info("handing off to agent")
	s.sessionMgr.UpdateState(ctx, sessionID, session.StateRunning, "Running agent")

	worklog := &worklogCollector{}

	// The commit the run started from: the guest checked it out, and the
	// agent's commits build on it.
	runStart, err := gitscm.ResolveRef(ctx, cloneDir, "HEAD")
	if err != nil && prep.git != nil {
		log.Error("could not read the commit the run starts from", "error", err)
		s.failRun(termCtx, rootCtx, sessionID, fmt.Errorf("read the commit the run starts from: %w", err))
		return
	}
	var gitWork *agent.GitWork
	if prep.git != nil {
		gitWork = &agent.GitWork{
			BaseBranch:    spec.baseBranch,
			RecentCommits: recentSubjects(ctx, cloneDir, spec.baseBranch, runStart, log),
		}
		if spec.pr != nil {
			gitWork.HeadBranch = spec.pr.headBranch
		}
	}

	agentCtx := &agent.Context{
		ProjectName: proj.Name,
		RepoURL:     proj.RepoURL,
		Branch:      branch,
		WorkingDir:  sess.GetWorkingDir(),
		SessionID:   sess.GetShellSessionID(),
		Prompt:      agentPrompt,
		Mode:        mode,
		Runner:      sess.GetRunner(),
		RepoContext: rc,
		PullRequest: prBehavior.PullRequest,
		Cost:        tracker,
		// Only the files the plan chose; the task message says which they are.
		PromptAttachments: promptAttachments,
		OnProgress:        s.makeProgressHandler(ctx, sessionID, worklog),
		GitWork:           gitWork,
	}

	// Run the agent; if it modifies files and the project has validation
	// steps, fold their pass/fail back into a single conversation so the
	// agent can fix what its own change broke. Each retry is gated by both
	// MaxValidationRetries and the shared cost budget.
	runBase := sess.GetBaseCommit()
	var conv agent.Conversation
	if s.agent != nil {
		conv, err = s.agent.Start(ctx, agentCtx)
		if err != nil {
			log.Error("agent start failed", "error", err)
			cause := context.Cause(rootCtx)
			if errors.Is(cause, cost.ErrBudgetExceeded) {
				s.failRun(termCtx, rootCtx, sessionID, fmt.Errorf("agent: %w", cause))
			} else {
				s.failRun(termCtx, rootCtx, sessionID, fmt.Errorf("agent: %w", err))
			}
			return
		}
		defer conv.Close()
	}

	// The steps the submission added run with the project's own, under the
	// mode's decision whether validation runs at all.
	loop := &validationLoop{
		sessionID: sessionID,
		mode:      mode,
		sandbox:   sess,
		cfg:       withRequestValidation(cfg, spec.validation),
		// Prompt steps check the change from where the run started.
		judge:      agent.PromptJudge(conv, runBase),
		maxRetries: costLimits.MaxValidationRetries,
		gateOnDiff: mode.WritesChanges,
		tracker:    tracker,
		log:        log,
	}
	var agentText string
	// The validation fixes of every round share one limit, so a history fix
	// that leads back to the validation gives it no new retries.
	validationFixes := 0
	if conv != nil {
		loop.fix = func(ctx context.Context, attempt int, followup string) error {
			if attempt > 0 {
				validationFixes++
			}
			if followup != "" && gitWork != nil {
				followup += "\n\n" + fixCommitSentence
			}
			var err error
			agentText, err = conv.Run(ctx, followup)
			// Persist partial cost regardless of success: spend up to a
			// failure is still interesting to users.
			s.sessionMgr.UpdateCost(termCtx, sessionID, tracker.Snapshot())
			if err != nil {
				log.Error("agent failed", "error", err)
				return &agentRunError{err}
			}
			return nil
		}
	}
	failLoop := func(err error) {
		var runErr *agentRunError
		var valErr *validationRunError
		switch {
		case errors.As(err, &runErr):
			cause := context.Cause(rootCtx)
			if errors.Is(cause, cost.ErrBudgetExceeded) {
				s.failRun(termCtx, rootCtx, sessionID, fmt.Errorf("agent: %w", cause))
			} else {
				s.failRun(termCtx, rootCtx, sessionID, fmt.Errorf("agent: %w", runErr.err))
			}
		case errors.As(err, &valErr):
			s.failRun(termCtx, rootCtx, sessionID, valErr.err)
		default:
			s.sessionMgr.Fail(termCtx, sessionID, err)
		}
	}
	outcome, err := loop.run(ctx, s)
	if err != nil {
		failLoop(err)
		return
	}

	// The agent commits its own work, and the delivery pushes those commits.
	// The host takes them out of the guest and checks them before anything
	// else happens. A problem gets one fix for each kind, then the run fails
	// with nothing delivered. A fix can change any file, so its result goes
	// through the validation again.
	var work *batchWork
	if prep.git != nil && conv != nil && forgeImpl != nil && !outcome.requiredFailed {
		work = &batchWork{
			s:        s,
			sb:       sess,
			cloneDir: cloneDir,
			start:    runStart,
			policy:   commitPolicyFor(prBehavior, prep.git),
			log:      log,
		}
		for {
			if err := work.sync(ctx); err != nil {
				log.Error("could not take the agent's work", "error", err)
				s.failRun(termCtx, rootCtx, sessionID, err)
				return
			}
			fix, refusal, err := work.check(ctx, !tracker.OverBudget())
			if err != nil {
				log.Error("could not check the agent's commits", "error", err)
				s.failRun(termCtx, rootCtx, sessionID, err)
				return
			}
			if refusal != "" {
				log.Error("the agent's commits cannot be delivered", "reason", refusal)
				s.failRun(termCtx, rootCtx, sessionID, errors.New(refusal))
				return
			}
			if fix == "" {
				break
			}
			s.sessionMgr.UpdateState(ctx, sessionID, session.StateRunning, "Fixing the agent's commits")
			_, err = conv.Run(ctx, fix)
			s.sessionMgr.UpdateCost(termCtx, sessionID, tracker.Snapshot())
			if err != nil {
				log.Error("agent failed", "error", err)
				failLoop(&agentRunError{err})
				return
			}
			loop.skipFirstFix = true
			loop.maxRetries = max(0, costLimits.MaxValidationRetries-validationFixes)
			if outcome, err = loop.run(ctx, s); err != nil {
				failLoop(err)
				return
			}
			if outcome.requiredFailed {
				// The verdict is delivered without the changes.
				work = nil
				break
			}
		}
	}
	valResult, requiredFailed := outcome.result, outcome.requiredFailed

	// Every run has a result, including a read-only one: for a mode that
	// commits it is the summary that becomes the commit message, and for one
	// that does not it is the agent's own final answer. Both are persisted, so
	// a mode that delivers nowhere is still readable afterwards.
	var agentResult *agent.Result
	switch {
	case conv == nil:
	case mode.WritesChanges():
		agentResult, err = conv.Summarize(ctx)
		if err != nil {
			log.Warn("failed to summarize agent run; using defaults", "error", err)
			agentResult = &agent.Result{
				Title:       "Apply agent changes",
				Description: "Automated changes by kvarn agent.",
			}
		}
	case strings.TrimSpace(agentText) != "":
		agentResult = &agent.Result{Description: agentText}
	}
	if agentResult != nil && agentResult.Description != "" {
		if err := s.sessionMgr.SetResult(termCtx, sessionID, agentResult.Description); err != nil {
			log.Warn("failed to record run result", "error", err)
		}
	}

	// Save cache (non-fatal on error).
	s.sessionMgr.UpdateState(ctx, sessionID, session.StateSetup, "Saving cache")
	if err := sess.SaveCache(ctx); err != nil {
		log.Warn("failed to save cache", "error", err)
	}
	// Opportunistic bounded LRU sweep after each save (non-fatal).
	if s.cacheProvider != nil && (s.cacheQuota.PerProjectBytes > 0 || s.cacheQuota.GlobalBytes > 0) {
		if report, err := s.cacheProvider.Evict(s.cacheQuota); err != nil {
			log.Warn("cache eviction failed", "error", err)
		} else if report.RemovedEntries > 0 {
			log.Info("cache evicted", "entries", report.RemovedEntries, "bytes_freed", report.BytesFreed)
		}
	}

	// Deliver the run's output wherever the mode says it goes.
	reviser, _ := conv.(agent.PullRequestReviser)
	userPrompt := spec.userPrompt
	if userPrompt == "" {
		userPrompt = agentPrompt
	}
	req := deliveryRequest{
		mode:        mode,
		sessionID:   sessionID,
		forgeImpl:   forgeImpl,
		proj:        proj,
		cfg:         cfg,
		agentResult: agentResult,
		baseBranch:  branch,
		cloneURL:    cloneURL,
		cloneDir:    cloneDir,
		creds:       creds,
		pr:          spec.pr,
		userPrompt:  userPrompt,
		metadata:    spec.metadata,
		worklog:     worklog.snapshot(),

		reviser: reviser,

		valResult:        valResult,
		validationFailed: requiredFailed,
		cost:             tracker.Snapshot(),
		behavior:         prBehavior,
		log:              log,
	}
	var prepareErr error
	if work != nil {
		prepareErr = work.ready().prepare(ctx, cloneDir, &req)
	}
	var plan *deliveryPlan
	var extras *deliveryExtras
	if prepareErr == nil {
		plan, extras, prepareErr = s.prepareDelivery(ctx, req)
	}
	// The commit to push must hold exactly the work that passed the checks.
	if prepareErr == nil && plan != nil && plan.Push != nil && work != nil {
		prepareErr = checkDeliveredTree(ctx, cloneDir, plan.Push.Commit, work.validatedTree)
	}

	// Final cost snapshot. The agent has already populated the session with
	// its partial snapshot above; this one captures any tail work, and the
	// CostEvent gives watchers a clear end-of-run summary. It is emitted before
	// the outcome is decided so a run that spent money and then failed to
	// submit still reports what it spent. A delivery's first attempt can still
	// spend — revising a pull request's text is a model call — so with a
	// delivery the record waits for that attempt.
	recordFinalCost := func() {
		finalReport := tracker.Snapshot()
		s.sessionMgr.UpdateCost(termCtx, sessionID, finalReport)
		s.sessionMgr.EmitEvent(termCtx, sessionID, session.CostEvent{
			SessionID: sessionID,
			Kind:      session.CostUpdateFinal,
			Report:    finalReport,
			Limit:     cost.Limit{MaxUSD: costLimits.MaxCostUSD, WarnFraction: costLimits.WarnThreshold},
		})
	}

	// A run whose work never reached the forge is not a success: reporting it as
	// completed with an empty pull_request_url hides the failure from anyone
	// listing sessions.
	if prepareErr != nil {
		recordFinalCost()
		log.Error("failed to submit changes", "error", prepareErr)
		s.failRun(termCtx, rootCtx, sessionID, prepareErr)
		return
	}

	if plan == nil {
		recordFinalCost()
		// The verdict has been delivered, so the run can now report what it
		// found.
		if requiredFailed {
			s.sessionMgr.Fail(termCtx, sessionID, errors.New("required validation steps failed"))
			return
		}
		log.Info("job completed successfully")
		s.sessionMgr.UpdateState(termCtx, sessionID, session.StateCompleted, "Completed")
		return
	}

	if requiredFailed {
		plan.FailAfter = "required validation steps failed"
	}
	// Everything the delivery needs is in the clone and the plan now, so the VM
	// goes back to the pool before the forge is asked for anything.
	sess.Close()
	extras.settle = recordFinalCost
	extras.jobCtx = rootCtx
	handedOff = s.deliveries.start(plan, cloneDir, extras, log)
}

// makeProgressHandler maps the agent's progress to session events and to the
// work log. A one-shot run and the turns of an interactive session report the
// same way, so a client reads both with the same code.
func (s *Service) makeProgressHandler(ctx context.Context, sessionID string, worklog *worklogCollector) func(agent.ProgressEvent) {
	return func(event agent.ProgressEvent) {
		switch e := event.(type) {
		case agent.ProgressTurn:
			// The session message names what the run is doing right now.
			// Only the start of a turn changes that answer: it replaces the
			// tool the last state change named, which by then has finished.
			if e.AgentID == "" && e.Phase == agent.TurnStarted {
				s.sessionMgr.UpdateState(ctx, sessionID, session.StateRunning, "thinking")
			}
			s.sessionMgr.EmitEvent(ctx, sessionID, session.AgentTurnEvent{
				SessionID: sessionID,
				AgentID:   e.AgentID,
				Phase:     turnPhaseToSession(e.Phase),
				Step:      e.Step,
				Model:     e.Model,
				Final:     e.Final,
			})
		case agent.ProgressRetry:
			s.sessionMgr.EmitEvent(ctx, sessionID, session.AgentRetryEvent{
				SessionID:   sessionID,
				AgentID:     e.AgentID,
				Step:        e.Step,
				Attempt:     e.Attempt,
				MaxAttempts: e.MaxAttempts,
				Delay:       e.Delay,
				StatusCode:  e.StatusCode,
				Provider:    e.Provider,
				Model:       e.Model,
				Error:       e.Error,
			})
		case agent.ProgressToolUse:
			// The worklog and the session message describe the parent's
			// work. A sub-agent's reads are how the parent did that work,
			// and they reach watchers through the event below.
			if e.AgentID == "" {
				s.sessionMgr.UpdateState(ctx, sessionID, session.StateRunning, e.ToolID)
				worklog.appendToolUse(e.ToolID, shortArgs(e.ArgumentsJSON))
			}
			s.sessionMgr.EmitEvent(ctx, sessionID, session.AgentToolUseEvent{
				SessionID:     sessionID,
				AgentID:       e.AgentID,
				ToolID:        e.ToolID,
				ArgumentsJSON: e.ArgumentsJSON,
			})
		case agent.ProgressToolResult:
			if e.IsError && e.AgentID == "" {
				worklog.appendToolError(e.ToolID, firstLine(e.Result))
			}
			s.sessionMgr.EmitEvent(ctx, sessionID, session.AgentToolResultEvent{
				SessionID: sessionID,
				AgentID:   e.AgentID,
				ToolID:    e.ToolID,
				Result:    e.Result,
				IsError:   e.IsError,
			})
		case agent.ProgressTextMessage:
			if e.AgentID == "" {
				worklog.appendText(e.Text)
			}
			s.sessionMgr.EmitEvent(ctx, sessionID, session.AgentMessageEvent{
				SessionID: sessionID,
				AgentID:   e.AgentID,
				Text:      e.Text,
				Final:     e.Final,
			})
		case agent.ProgressSubAgent:
			s.sessionMgr.EmitEvent(ctx, sessionID, session.SubAgentEvent{
				SessionID:   sessionID,
				AgentID:     e.AgentID,
				Name:        e.Name,
				Description: e.Description,
				Phase:       subAgentPhaseToSession(e.Phase),
				Model:       e.Model,
				Steps:       e.Steps,
				Duration:    e.Duration,
				Error:       e.Error,
			})
		}
	}
}

// formatBytes renders a byte count using GiB/MiB units, matching the way kvarn.yml
// declares vm.memory/vm.disk so queue messages read consistently with the config.
func formatBytes(b uint64) string {
	const (
		mib = uint64(1024 * 1024)
		gib = uint64(1024) * mib
	)
	if b >= gib && b%gib == 0 {
		return fmt.Sprintf("%dG", b/gib)
	}
	if b >= gib {
		return fmt.Sprintf("%.1fG", float64(b)/float64(gib))
	}
	return fmt.Sprintf("%dM", b/mib)
}

// ccPrefix matches a leading Conventional Commit prefix: one of the recognized
// type words, an optional (scope), an optional ! breaking-change marker, and
// the colon. Restricting to known types avoids mangling ordinary titles that
// merely start with a "word:" (e.g. "Note: ...").
var ccPrefix = regexp.MustCompile(`(?i)^(?:feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert)(\([^)]*\))?!?:\s*`)

// nonSlugChars matches runs of characters that aren't lowercase alphanumerics,
// so they can be collapsed into a single hyphen.
var nonSlugChars = regexp.MustCompile(`[^a-z0-9]+`)

const maxBranchSlugLen = 50

// branchSlug derives a human-readable, git-ref-safe branch component from a
// commit title. The Conventional Commit prefix is stripped because the branch
// already carries a namespace prefix, so the type/scope would only add noise.
// Returns "" when nothing usable remains, in which case the caller falls back
// to the session id alone.
func branchSlug(title string) string {
	s := ccPrefix.ReplaceAllString(title, "")
	s = strings.ToLower(s)
	s = nonSlugChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > maxBranchSlugLen {
		s = s[:maxBranchSlugLen]
		// Trim back to the last word boundary to avoid cutting mid-word,
		// unless the truncated slug is a single long word with no boundary.
		if i := strings.LastIndex(s, "-"); i > 0 {
			s = s[:i]
		}
		s = strings.Trim(s, "-")
	}
	return s
}

// makeEventAdapter translates sandbox Events to session state updates.
func (s *Service) makeEventAdapter(ctx context.Context, sessionID string) func(sandbox.Event) {
	return s.makeEventAdapterHolding(ctx, sessionID, "")
}

// makeEventAdapterHolding is makeEventAdapter, but a non-empty hold replaces
// every state the events would move the session to, so only the message
// shows the progress. A resuming interactive session boots this way: its
// state stays resuming until it is live again.
func (s *Service) makeEventAdapterHolding(ctx context.Context, sessionID string, hold session.State) func(sandbox.Event) {
	return func(e sandbox.Event) {
		var state session.State
		var message string
		switch ev := e.(type) {
		case sandbox.ProvisioningEvent:
			state = session.StateProvisioning
			message = "Provisioning VM"
		case sandbox.ProvisionedEvent:
			if ev.VmInfo != nil {
				s.sessionMgr.EmitEvent(ctx, sessionID, session.VmInfoEvent{
					SessionID:   sessionID,
					CpuCount:    ev.VmInfo.CpuCount,
					CpuModel:    ev.VmInfo.CpuModel,
					MemTotalMB:  ev.VmInfo.MemTotalMb,
					MemAvailMB:  ev.VmInfo.MemAvailableMb,
					DiskUsedMB:  ev.VmInfo.DiskUsedMb,
					DiskTotalMB: ev.VmInfo.DiskTotalMb,
				})
			}
			return
		case sandbox.TransferringEvent:
			state = session.StateTransferring
			message = "Transferring files"
		case sandbox.TransferProgressEvent:
			s.sessionMgr.EmitEvent(ctx, sessionID, session.TransferProgressEvent{
				SessionID:  sessionID,
				BytesSent:  ev.BytesSent,
				TotalBytes: ev.TotalBytes,
			})
			return
		case sandbox.DependenciesInstallingEvent:
			state = session.StateInstallingDependencies
			message = "Installing dependencies"
		case sandbox.DependenciesInstalledEvent:
			return
		case sandbox.DependencyOutputEvent:
			s.sessionMgr.EmitEvent(ctx, sessionID, session.DependencyOutputEvent{
				SessionID: sessionID,
				Stdout:    ev.Stdout,
				Stderr:    ev.Stderr,
			})
			return
		case sandbox.ToolProvisioningEvent:
			state = session.StateInstallingDependencies
			message = fmt.Sprintf("Provisioning %s", ev.Tool)
		case sandbox.ToolProvisionedEvent:
			return
		case sandbox.EgressDeniedEvent:
			// Not a session event: a denial is only interesting next to the
			// failure it caused, and that failure carries the host list.
			slog.Info("egress denied", "session_id", sessionID, "host", ev.Host)
			return
		case sandbox.ToolProvisionOutputEvent:
			// Provisioning output rides the dependency-output event so a live
			// `mise install` streams to a watching client without a new durable
			// event kind for what a viewer reads as the same phase.
			s.sessionMgr.EmitEvent(ctx, sessionID, session.DependencyOutputEvent{
				SessionID: sessionID,
				Stdout:    ev.Stdout,
				Stderr:    ev.Stderr,
			})
			return
		case sandbox.CacheRestoringEvent:
			state = session.StateSetup
			message = "Restoring cache"
		case sandbox.CacheProgressEvent:
			s.sessionMgr.EmitEvent(ctx, sessionID, session.CacheProgressEvent{
				SessionID: sessionID,
				Path:      ev.Path,
				Index:     ev.Index,
				Total:     ev.Total,
				Restoring: ev.Restoring,
			})
			return
		case sandbox.CacheRestoredEvent:
			state = session.StateSetup
			if hold != "" {
				state = hold
			}
			// Each skipped path gets a line of its own before the summary, so
			// a job that starts cold tells its user which cache it lost and
			// why.
			for _, skip := range ev.Skipped {
				s.sessionMgr.UpdateState(ctx, sessionID, state,
					fmt.Sprintf("Cache path %s not restored: %s", skip.Path, skip.Reason))
			}
			message = "Cache restored"
		case sandbox.CacheSavingEvent:
			state = session.StateSetup
			message = "Saving cache"
		case sandbox.CacheSavedEvent:
			state = session.StateSetup
			message = "Cache saved"
		case sandbox.SessionCreatingEvent:
			state = session.StateSetup
			message = "Creating shell session"
		case sandbox.SessionCreatedEvent:
			state = session.StateSetup
			message = "Shell session created"
		case sandbox.ConsoleOutputEvent:
			s.sessionMgr.EmitEvent(ctx, sessionID, session.ConsoleOutputEvent{
				SessionID: sessionID,
				Output:    ev.Output,
			})
			return
		default:
			return
		}
		if hold != "" {
			state = hold
		}
		s.sessionMgr.UpdateState(ctx, sessionID, state, message)
	}
}

func (s *Service) GetSession(ctx context.Context, req *v1.GetSessionRequest) (*v1.GetSessionResponse, error) {
	if s.sessionMgr == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "sessions not configured")
	}

	sess, err := s.sessionMgr.Get(ctx, req.SessionId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}

	if err := s.authorizeProject(ctx, sess.ProjectName, kvarnv1connect.OrchestratorServiceGetSessionProcedure); err != nil {
		return nil, err
	}

	return sessionToProto(sess), nil
}

// GetSessionResult returns what a run produced in writing. It is how a mode
// that delivers nowhere is read: the answer a research run wrote, or the review
// a read-only audit produced, without replaying the whole event log to find the
// final assistant message.
func (s *Service) GetSessionResult(ctx context.Context, req *v1.GetSessionResultRequest) (*v1.GetSessionResultResponse, error) {
	if s.sessionMgr == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "sessions not configured")
	}

	sess, err := s.sessionMgr.Get(ctx, req.SessionId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}

	if err := s.authorizeProject(ctx, sess.ProjectName, kvarnv1connect.OrchestratorServiceGetSessionResultProcedure); err != nil {
		return nil, err
	}

	return &v1.GetSessionResultResponse{
		SessionId: sess.ID,
		State:     string(sess.State),
		Result:    sess.Result,
	}, nil
}

// sessionToProto renders a session as the wire message shared by GetSession
// and ListSessions.
func sessionToProto(sess *session.Session) *v1.GetSessionResponse {
	return &v1.GetSessionResponse{
		SessionId:       sess.ID,
		Project:         sess.ProjectName,
		State:           string(sess.State),
		Message:         sess.Message,
		Error:           sess.Error,
		Prompt:          sess.Prompt,
		PullRequestUrl:  sess.PullRequestURL,
		Mode:            sess.Mode,
		Cost:            costReportToProto(sess.Cost),
		PrRef:           sess.PRRef,
		HeadBranch:      sess.HeadBranch,
		BaseBranch:      sess.BaseBranch,
		ParentSessionId: sess.ParentSessionID,
		Continuation:    sess.Continuation,
		CreatedAt:       timestamppb.New(sess.CreatedAt),
		UpdatedAt:       timestamppb.New(sess.UpdatedAt),
		QueuedAt:        timestamppb.New(sess.QueuedAt),
		Priority:        int32(sess.Priority),
		Attempts:        int32(sess.Attempts),
		Metadata:        sess.Metadata,
		Attachments:     attachmentInfosToProto(sess.Attachments),
		Interactive:     sess.Interactive,
	}
}

// parseStates resolves the state names on a filtering request. An unknown name
// is refused rather than matched against nothing, so a misspelled state is a
// visible error instead of an empty listing.
func parseStates(names []string) ([]session.State, error) {
	if len(names) == 0 {
		return nil, nil
	}
	states := make([]session.State, 0, len(names))
	for _, name := range names {
		st, err := session.ParseState(name)
		if err != nil {
			return nil, err
		}
		states = append(states, st)
	}
	return states, nil
}

// Server-side bounds for ListSessions paging.
const (
	defaultSessionsLimit = 100
	maxSessionsLimit     = 500
)

func (s *Service) ListSessions(ctx context.Context, req *v1.ListSessionsRequest) (*v1.ListSessionsResponse, error) {
	if s.sessionMgr == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "sessions not configured")
	}

	limit := int(req.Limit)
	if limit <= 0 {
		limit = defaultSessionsLimit
	}
	if limit > maxSessionsLimit {
		limit = maxSessionsLimit
	}

	cursorTime, cursorID, err := decodePageCursor(req.PageCursor)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("page_cursor: %w", err).Error())
	}

	states, err := parseStates(req.States)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}

	var createdAfter time.Time
	if ts := req.CreatedAfter; ts != nil {
		createdAfter = ts.AsTime()
	}

	// When auth is enabled, restrict the listing to the projects the key
	// covers. A missing identity (unreachable behind the interceptor) yields
	// an empty list rather than an error.
	id, hasIdentity := auth.IdentityFrom(ctx)
	allowed := func(projectName string) bool {
		if !s.authEnabled {
			return true
		}
		return hasIdentity && id.AllowsProject(projectName)
	}

	// Over-fetch and re-page: the identity post-filter can drop rows from the
	// middle of a store page, so keep pulling batches (advancing the keyset
	// cursor) until we have a full page of authorized rows or the store is
	// exhausted. next_page_cursor points at the last *included* row.
	var (
		included []*session.Session
		lastRow  *session.Session
	)
	// A preview borrows a session to report its boot through, but nobody
	// submitted it as work: listing it next to the jobs makes the queue read as
	// if the previews were somebody's requests. Excluded unless asked for.
	var withoutKeys []string
	if !req.IncludePreviews {
		withoutKeys = []string{previewSessionMarker}
	}

	for len(included) < limit {
		batch, err := s.sessionMgr.List(ctx, session.SessionFilter{
			Project:             req.Project,
			PRRef:               req.PrRef,
			Mode:                req.Mode,
			States:              states,
			ActiveOnly:          req.ActiveOnly,
			CreatedAfter:        createdAfter,
			Metadata:            req.GetMetadata(),
			WithoutMetadataKeys: withoutKeys,
			Limit:               limit,
			AfterCreatedAt:      cursorTime,
			AfterID:             cursorID,
		})
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		if len(batch) == 0 {
			break
		}
		for _, sess := range batch {
			cursorTime, cursorID = sess.CreatedAt, sess.ID
			if !allowed(sess.ProjectName) {
				continue
			}
			included = append(included, sess)
			lastRow = sess
			if len(included) == limit {
				break
			}
		}
		if len(batch) < limit {
			// Store returned a short page: no more rows to fetch.
			break
		}
	}

	resp := make([]*v1.GetSessionResponse, 0, len(included))
	for _, sess := range included {
		resp = append(resp, sessionToProto(sess))
	}

	nextCursor := ""
	if len(included) == limit && lastRow != nil {
		nextCursor = encodePageCursor(lastRow.CreatedAt, lastRow.ID)
	}

	return &v1.ListSessionsResponse{
		Sessions:       resp,
		NextPageCursor: nextCursor,
	}, nil
}

// encodePageCursor / decodePageCursor serialize the (created_at, id) keyset
// cursor as an opaque base64 token. created_at is carried as unix micros UTC to
// match the store ordering exactly.
func encodePageCursor(createdAt time.Time, id string) string {
	raw := fmt.Sprintf("%d|%s", createdAt.UTC().UnixMicro(), id)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodePageCursor(cursor string) (time.Time, string, error) {
	if cursor == "" {
		return time.Time{}, "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid cursor encoding")
	}
	sep := strings.IndexByte(string(raw), '|')
	if sep < 0 {
		return time.Time{}, "", fmt.Errorf("malformed cursor")
	}
	micros, err := strconv.ParseInt(string(raw[:sep]), 10, 64)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("malformed cursor timestamp")
	}
	return time.UnixMicro(micros).UTC(), string(raw[sep+1:]), nil
}

func (s *Service) WatchSession(ctx context.Context, req *v1.WatchSessionRequest, stream kvarnv1connect.OrchestratorServiceWatchSessionServerStream) error {
	if s.sessionMgr == nil {
		return connect.NewError(connect.CodeUnimplemented, "sessions not configured")
	}

	// Resolve the session first so we can authorize against its project before
	// streaming any events.
	sess, err := s.sessionMgr.Get(ctx, req.SessionId)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}
	if err := s.authorizeProject(ctx, sess.ProjectName, kvarnv1connect.OrchestratorServiceWatchSessionProcedure); err != nil {
		return err
	}

	ch, err := s.sessionMgr.Watch(ctx, req.SessionId, req.FromSequence)
	if err != nil {
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}

	for we := range ch {
		update := sessionEventToUpdate(we)
		if update != nil {
			if err := stream.Send(update); err != nil {
				return err
			}
		}
	}

	return nil
}

func (s *Service) ListSessionEvents(ctx context.Context, req *v1.ListSessionEventsRequest) (*v1.ListSessionEventsResponse, error) {
	if s.sessionMgr == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "sessions not configured")
	}

	sess, err := s.sessionMgr.Get(ctx, req.SessionId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}
	if err := s.authorizeProject(ctx, sess.ProjectName, kvarnv1connect.OrchestratorServiceListSessionEventsProcedure); err != nil {
		return nil, err
	}

	limit := int(req.Limit)
	if limit <= 0 {
		limit = defaultSessionEventsLimit
	}
	if limit > maxSessionEventsLimit {
		limit = maxSessionEventsLimit
	}

	events, err := s.sessionMgr.ListEvents(ctx, req.SessionId, req.AfterSequence, limit)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}

	var (
		updates []*v1.SessionUpdate
		lastSeq int64
	)
	for _, we := range events {
		update := sessionEventToUpdate(we)
		if update == nil {
			continue
		}
		updates = append(updates, update)
		lastSeq = we.Seq
	}

	return &v1.ListSessionEventsResponse{
		Events:       updates,
		LastSequence: lastSeq,
	}, nil
}

// Server-side bounds for ListSessionEvents polling.
const (
	defaultSessionEventsLimit = 500
	maxSessionEventsLimit     = 2000
)

// sessionEventToUpdate converts an internal session event — with its durable
// sequence (0 for ephemeral) and the time it happened — into the proto
// SessionUpdate. Returns nil for events that have no wire representation.
// Shared by WatchSession streaming and ListSessionEvents polling.
func sessionEventToUpdate(we session.WatchEvent) *v1.SessionUpdate {
	var update *v1.SessionUpdate
	switch e := we.Event.(type) {
	case session.StateChangeEvent:
		update = &v1.SessionUpdate{
			SessionId: e.Session.ID,
			Project:   e.Session.ProjectName,
			Event: &v1.SessionUpdate_StateChange{
				StateChange: &v1.StateChange{
					State:   string(e.Session.State),
					Message: e.Session.Message,
					Error:   e.Session.Error,
				},
			},
		}
	case session.AgentMessageEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_AgentMessage{
				AgentMessage: &v1.AgentMessage{
					Text:    e.Text,
					Final:   e.Final,
					AgentId: e.AgentID,
				},
			},
		}
	case session.AgentToolUseEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_AgentToolUse{
				AgentToolUse: &v1.AgentToolUse{
					ToolId:        e.ToolID,
					ArgumentsJson: e.ArgumentsJSON,
					AgentId:       e.AgentID,
				},
			},
		}
	case session.AgentToolResultEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_AgentToolResult{
				AgentToolResult: &v1.AgentToolResult{
					ToolId:  e.ToolID,
					Result:  e.Result,
					IsError: e.IsError,
					AgentId: e.AgentID,
				},
			},
		}
	case session.StepResultEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_StepResult{
				StepResult: &v1.StepResult{
					Name:     e.Name,
					Phase:    stepPhaseToProto(e.Phase),
					ExitCode: e.ExitCode,
					Stdout:   e.Stdout,
					Stderr:   e.Stderr,
					Passed:   e.Passed,
					Skipped:  e.Skipped,
				},
			},
		}
	case session.StepOutputEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_StepOutput{
				StepOutput: &v1.StepOutput{
					Name:   e.Name,
					Phase:  stepPhaseToProto(e.Phase),
					Stdout: e.Stdout,
					Stderr: e.Stderr,
				},
			},
		}
	case session.VmInfoEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_VmInfo{
				VmInfo: &v1.VmInfo{
					CpuCount:       e.CpuCount,
					CpuModel:       e.CpuModel,
					MemTotalMb:     e.MemTotalMB,
					MemAvailableMb: e.MemAvailMB,
					DiskUsedMb:     e.DiskUsedMB,
					DiskTotalMb:    e.DiskTotalMB,
				},
			},
		}
	case session.TransferProgressEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_TransferProgress{
				TransferProgress: &v1.TransferProgress{
					BytesSent:  e.BytesSent,
					TotalBytes: e.TotalBytes,
				},
			},
		}
	case session.DependencyOutputEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_DependencyOutput{
				DependencyOutput: &v1.DependencyOutput{
					Stdout: e.Stdout,
					Stderr: e.Stderr,
				},
			},
		}
	case session.CacheProgressEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_CacheProgress{
				CacheProgress: &v1.CacheProgress{
					Path:      e.Path,
					Index:     int32(e.Index),
					Total:     int32(e.Total),
					Restoring: e.Restoring,
				},
			},
		}
	case session.PullRequestEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_PullRequestCreated{
				PullRequestCreated: &v1.PullRequestCreated{
					Url:    e.URL,
					Ref:    e.Ref,
					Branch: e.Branch,
				},
			},
		}
	case session.CostEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_CostUpdate{
				CostUpdate: &v1.CostUpdate{
					Kind:         costKindToProto(e.Kind),
					Report:       costReportToProto(e.Report),
					LimitUsd:     e.Limit.MaxUSD,
					WarnFraction: e.Limit.WarnFraction,
				},
			},
		}
	case session.AgentTurnEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_AgentTurn{
				AgentTurn: &v1.AgentTurn{
					Phase:   turnPhaseToProto(e.Phase),
					AgentId: e.AgentID,
					Step:    int32(e.Step),
					Final:   e.Final,
					Model:   e.Model,
				},
			},
		}
	case session.SubAgentEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_SubAgent{
				SubAgent: &v1.SubAgent{
					AgentId:     e.AgentID,
					Name:        e.Name,
					Description: e.Description,
					Phase:       subAgentPhaseToProto(e.Phase),
					Model:       e.Model,
					Steps:       int32(e.Steps),
					DurationMs:  e.Duration.Milliseconds(),
					Error:       e.Error,
				},
			},
		}
	case session.AgentRetryEvent:
		update = &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_AgentRetry{
				AgentRetry: &v1.AgentRetry{
					AgentId:     e.AgentID,
					Step:        int32(e.Step),
					Attempt:     int32(e.Attempt),
					MaxAttempts: int32(e.MaxAttempts),
					DelayMs:     e.Delay.Milliseconds(),
					StatusCode:  int32(e.StatusCode),
					Provider:    e.Provider,
					Model:       e.Model,
					Error:       e.Error,
				},
			},
		}
	case session.BootTimingEvent:
		update = bootTimingToUpdate(e)
	default:
		update = interactiveEventToUpdate(we.Event)
	}
	if update != nil {
		update.Sequence = we.Seq
		if !we.At.IsZero() {
			update.Timestamp = timestamppb.New(we.At)
		}
	}
	return update
}

// BridgeHandler returns the dispatch.Handler for this service, which implements
// kvarnv1connect.BridgeServiceHandler.
func (s *Service) BridgeHandler() *dispatch.Handler {
	return s.bridgeHandler
}

// makeOutputCallback creates an OnOutput callback that emits StepOutputEvents.
func (s *Service) makeOutputCallback(ctx context.Context, sessionID string) sandbox.OnOutput {
	return func(stepName string, phase string, stdout string, stderr string) {
		var sp session.StepPhase
		switch phase {
		case "setup":
			sp = session.StepPhaseSetup
		case "health_check":
			sp = session.StepPhaseHealthCheck
		case "validation_required":
			sp = session.StepPhaseValidationRequired
		case "validation_advisory":
			sp = session.StepPhaseValidationAdvisory
		}

		s.sessionMgr.EmitEvent(ctx, sessionID, session.StepOutputEvent{
			SessionID: sessionID,
			Name:      stepName,
			Phase:     sp,
			Stdout:    stdout,
			Stderr:    stderr,
		})
	}
}

// makeStepCallback creates an OnStepDone callback that emits StepResultEvents.
func (s *Service) makeStepCallback(ctx context.Context, sessionID string) sandbox.OnStepDone {
	return func(result sandbox.StepResult, phase string) {
		var sp session.StepPhase
		switch phase {
		case "setup":
			sp = session.StepPhaseSetup
		case "health_check":
			sp = session.StepPhaseHealthCheck
		case "validation_required":
			sp = session.StepPhaseValidationRequired
		case "validation_advisory":
			sp = session.StepPhaseValidationAdvisory
		}

		passed := result.ExitCode == 0 && result.Err == nil
		s.sessionMgr.EmitEvent(ctx, sessionID, session.StepResultEvent{
			SessionID: sessionID,
			Name:      result.Name,
			Phase:     sp,
			ExitCode:  result.ExitCode,
			Stdout:    result.Stdout,
			Stderr:    result.Stderr,
			Passed:    passed,
			Skipped:   result.Skipped,
		})
	}
}

// costReportToProto converts an internal cost.Report into its proto shape.
// Returns nil for the zero report so the wire format stays unset when no
// spend was recorded.
func costReportToProto(r cost.Report) *v1.CostReport {
	if r.InputTokens == 0 && r.OutputTokens == 0 && r.CachedTokens == 0 && r.TotalUSD == 0 && len(r.PerModel) == 0 {
		return nil
	}
	ids := make([]string, 0, len(r.PerModel))
	for id := range r.PerModel {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	perModel := make([]*v1.ModelCost, 0, len(ids))
	for _, id := range ids {
		m := r.PerModel[id]
		perModel = append(perModel, &v1.ModelCost{
			ModelId:      m.ModelID,
			InputTokens:  m.InputTokens,
			OutputTokens: m.OutputTokens,
			CachedTokens: m.CachedTokens,
			TotalUsd:     m.TotalUSD,
		})
	}
	return &v1.CostReport{
		InputTokens:  r.InputTokens,
		OutputTokens: r.OutputTokens,
		CachedTokens: r.CachedTokens,
		TotalUsd:     r.TotalUSD,
		PerModel:     perModel,
	}
}

func costKindToProto(k session.CostUpdateKind) v1.CostUpdateKind {
	switch k {
	case session.CostUpdateWarning:
		return v1.CostUpdateKind_COST_UPDATE_KIND_WARNING
	case session.CostUpdateOverBudget:
		return v1.CostUpdateKind_COST_UPDATE_KIND_OVER_BUDGET
	case session.CostUpdateFinal:
		return v1.CostUpdateKind_COST_UPDATE_KIND_FINAL
	default:
		return v1.CostUpdateKind_COST_UPDATE_KIND_UNSPECIFIED
	}
}

// secretRefs maps kvarn.yml secret declarations to resolution refs. The two
// types are deliberately decoupled (project knows nothing about resolution);
// the mapping lives at the call site.
func secretRefs(refs []projconfig.SecretRef) []secret.Ref {
	out := make([]secret.Ref, len(refs))
	for i, r := range refs {
		out[i] = secret.Ref{Name: r.Name, Scheme: r.Scheme, Hosts: r.Hosts}
	}
	return out
}

// managedSecrets translates resolved managed secrets into the proxy's
// injector input.
func managedSecrets(m map[string]secret.Managed) map[string]egressproxy.ManagedSecret {
	out := make(map[string]egressproxy.ManagedSecret, len(m))
	for ph, ms := range m {
		out[ph] = egressproxy.ManagedSecret{
			Value:  ms.Value,
			Scheme: egressproxy.Scheme(ms.Scheme),
			Hosts:  ms.Hosts,
		}
	}
	return out
}

func turnPhaseToSession(p agent.TurnPhase) session.AgentTurnPhase {
	switch p {
	case agent.TurnStarted:
		return session.AgentTurnStarted
	case agent.TurnResponding:
		return session.AgentTurnResponding
	case agent.TurnEnded:
		return session.AgentTurnEnded
	default:
		return 0
	}
}

func turnPhaseToProto(p session.AgentTurnPhase) v1.AgentTurnPhase {
	switch p {
	case session.AgentTurnStarted:
		return v1.AgentTurnPhase_AGENT_TURN_PHASE_STARTED
	case session.AgentTurnResponding:
		return v1.AgentTurnPhase_AGENT_TURN_PHASE_RESPONDING
	case session.AgentTurnEnded:
		return v1.AgentTurnPhase_AGENT_TURN_PHASE_ENDED
	default:
		return v1.AgentTurnPhase_AGENT_TURN_PHASE_UNSPECIFIED
	}
}

func subAgentPhaseToSession(p agent.SubAgentPhase) session.SubAgentPhase {
	switch p {
	case agent.SubAgentStarted:
		return session.SubAgentStarted
	case agent.SubAgentFinished:
		return session.SubAgentFinished
	default:
		return 0
	}
}

func subAgentPhaseToProto(p session.SubAgentPhase) v1.SubAgentPhase {
	switch p {
	case session.SubAgentStarted:
		return v1.SubAgentPhase_SUB_AGENT_PHASE_STARTED
	case session.SubAgentFinished:
		return v1.SubAgentPhase_SUB_AGENT_PHASE_FINISHED
	default:
		return v1.SubAgentPhase_SUB_AGENT_PHASE_UNSPECIFIED
	}
}

func stepPhaseToProto(sp session.StepPhase) v1.StepPhase {
	switch sp {
	case session.StepPhaseSetup:
		return v1.StepPhase_STEP_PHASE_SETUP
	case session.StepPhaseHealthCheck:
		return v1.StepPhase_STEP_PHASE_HEALTH_CHECK
	case session.StepPhaseValidationRequired:
		return v1.StepPhase_STEP_PHASE_VALIDATION_REQUIRED
	case session.StepPhaseValidationAdvisory:
		return v1.StepPhase_STEP_PHASE_VALIDATION_ADVISORY
	default:
		return v1.StepPhase_STEP_PHASE_UNSPECIFIED
	}
}
