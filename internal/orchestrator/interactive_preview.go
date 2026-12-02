package orchestrator

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/preview"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/session"
)

// A chat can serve a preview of its work in progress from its own VM. The
// serve steps run in the worktree the agent edits, so the preview follows the
// agent's changes without a new VM. The preview manager routes to it but does
// not own the VM (see previewsession.go); this file is the chat's half.
//
// Whether a chat serves a preview is decided once, at its first boot, from
// the request and the kvarn.yml of the base commit, and stored on the
// session. A preview widens the VM's egress by `preview.network`, so a resume
// uses the stored decision and never one read from a kvarn.yml the agent may
// have changed.

// sessionLabelLen is the length of a chat's preview label. 36^8 labels make a
// collision with another chat's preview unlikely, and a collision is found
// when the record claims its hostnames, so it only costs another label.
const sessionLabelLen = 8

// sessionLabelAttempts is how many labels a chat tries before it gives up on
// free hostnames.
const sessionLabelAttempts = 5

// sessionLabelAlphabet is what a label is made of: characters valid in any
// part of a DNS label.
const sessionLabelAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// chatPreviewDecision is whether a chat serves a preview, as stored on its
// session.
type chatPreviewDecision struct {
	on bool
	// label is what `{session}` expands to in the chat's hostnames.
	label string
}

// chatPreviewPlan is a chat's preview decision with its hostnames resolved
// for one boot.
type chatPreviewPlan struct {
	chatPreviewDecision
	// sites are the chat's preview addresses. Nil when the preview is off, or
	// when the hostnames could not be resolved for this boot.
	sites []projconfig.ResolvedSite
}

// previewChoiceFromProto maps the request's tri-state onto the session's.
func previewChoiceFromProto(p v1.InteractivePreview) session.PreviewChoice {
	switch p {
	case v1.InteractivePreview_INTERACTIVE_PREVIEW_ON:
		return session.PreviewOn
	case v1.InteractivePreview_INTERACTIVE_PREVIEW_OFF:
		return session.PreviewOff
	default:
		return session.PreviewDefault
	}
}

// checkPreviewRequest refuses a request for a chat preview that this host
// cannot serve. What kvarn.yml says is checked at the first boot, because the
// repository is not cloned yet.
func (s *Service) checkPreviewRequest(proj *project.Project, choice session.PreviewChoice) error {
	if choice != session.PreviewOn {
		return nil
	}
	if !s.previews.enabled() {
		return connect.NewError(connect.CodeFailedPrecondition,
			"interactive_preview is on, but "+ErrPreviewsDisabled.Error())
	}
	if _, err := s.previewDomain(proj); err != nil {
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Sprintf("interactive_preview is on, but %v", err))
	}
	return nil
}

// wantChatPreview applies the request to what the base commit's kvarn.yml
// and the operator allow. An explicit ON that cannot be served fails the
// boot; a repository default that cannot be served is only logged.
func (s *Service) wantChatPreview(spec jobSpec, request session.PreviewChoice, cfg *projconfig.Config, log *slog.Logger) (bool, error) {
	declared := cfg != nil && cfg.Preview.Enabled()
	switch request {
	case session.PreviewOff:
		return false, nil
	case session.PreviewOn:
		if !s.previews.enabled() {
			return false, fmt.Errorf("interactive_preview is on, but %w", ErrPreviewsDisabled)
		}
		if _, err := s.previewDomain(spec.proj); err != nil {
			return false, fmt.Errorf("interactive_preview is on, but %w", err)
		}
		if !declared {
			return false, errors.New("interactive_preview is on, but the kvarn.yml of the base commit declares no preview sites: " +
				"add a `preview:` block with at least one site")
		}
		return true, nil
	default:
		if !declared || !cfg.Preview.Interactive.Enabled {
			return false, nil
		}
		if !s.previews.enabled() {
			log.Info("kvarn.yml turns chat previews on, but previews are not configured on this host")
			return false, nil
		}
		if _, err := s.previewDomain(spec.proj); err != nil {
			log.Info("kvarn.yml turns chat previews on, but the project cannot have previews", "reason", err)
			return false, nil
		}
		return true, nil
	}
}

// decideChatPreview makes the chat's preview decision at its first boot and
// stores it, or returns the decision a boot already stored. A chat that
// serves a preview gets a label and a preview record that claims its
// hostnames, both before its VM boots.
func (s *Service) decideChatPreview(ctx context.Context, spec jobSpec, cfg *projconfig.Config, branch string, log *slog.Logger) (chatPreviewPlan, error) {
	sess, err := s.sessionMgr.Get(ctx, spec.sessionID)
	if err != nil {
		return chatPreviewPlan{}, fmt.Errorf("read the session: %w", err)
	}
	switch sess.PreviewDecision {
	case session.PreviewOff:
		return chatPreviewPlan{}, nil
	case session.PreviewOn:
		plan := chatPreviewPlan{chatPreviewDecision: chatPreviewDecision{on: true, label: sess.PreviewLabel}}
		sites, err := s.chatPreviewSites(spec.proj, cfg, sess.PreviewLabel)
		if err == nil {
			err = s.previews.registerSession(ctx, chatPreviewRecord(spec, branch, sites))
		}
		if err != nil {
			log.Warn("the chat's preview cannot serve on this boot", "error", err)
			return plan, nil
		}
		plan.sites = sites
		return plan, nil
	}

	want, err := s.wantChatPreview(spec, sess.PreviewRequest, cfg, log)
	if err != nil {
		return chatPreviewPlan{}, err
	}
	if !want {
		if err := s.sessionMgr.DecidePreview(ctx, spec.sessionID, session.PreviewOff, ""); err != nil {
			return chatPreviewPlan{}, fmt.Errorf("store the preview decision: %w", err)
		}
		return chatPreviewPlan{}, nil
	}

	// Only an explicit request fails the chat. A repository default whose
	// names cannot be made leaves the chat without a preview, and says why.
	refuse := func(err error) (chatPreviewPlan, error) {
		if sess.PreviewRequest == session.PreviewOn {
			return chatPreviewPlan{}, err
		}
		log.Warn("the chat cannot serve a preview", "error", err)
		s.sessionMgr.EmitEvent(ctx, spec.sessionID, session.PreviewEvent{
			SessionID: spec.sessionID, State: session.PreviewFailed, Error: err.Error(),
		})
		if derr := s.sessionMgr.DecidePreview(ctx, spec.sessionID, session.PreviewOff, ""); derr != nil {
			return chatPreviewPlan{}, fmt.Errorf("store the preview decision: %w", derr)
		}
		return chatPreviewPlan{}, nil
	}

	for range sessionLabelAttempts {
		label := newSessionLabel()
		sites, err := s.chatPreviewSites(spec.proj, cfg, label)
		if err != nil {
			return refuse(err)
		}
		err = s.previews.registerSession(ctx, chatPreviewRecord(spec, branch, sites))
		if errors.Is(err, preview.ErrHostTaken) {
			continue
		}
		if err != nil {
			return refuse(fmt.Errorf("claim the preview hostnames: %w", err))
		}
		if err := s.sessionMgr.DecidePreview(ctx, spec.sessionID, session.PreviewOn, label); err != nil {
			s.previews.removeSession(ctx, preview.SessionPreviewID(spec.sessionID))
			return chatPreviewPlan{}, fmt.Errorf("store the preview decision: %w", err)
		}
		log.Info("the chat serves a preview", "label", label)
		return chatPreviewPlan{
			chatPreviewDecision: chatPreviewDecision{on: true, label: label},
			sites:               sites,
		}, nil
	}
	return refuse(errors.New("could not find preview hostnames that no other preview holds"))
}

// chatPreviewPlanFor resolves a decision a first boot stored, for a boot that
// resumes the chat. A failure leaves the preview on, because the decision is
// what sets the VM's egress, but without addresses.
func (s *Service) chatPreviewPlanFor(spec jobSpec, cfg *projconfig.Config, log *slog.Logger) chatPreviewPlan {
	plan := chatPreviewPlan{chatPreviewDecision: spec.preview}
	if !plan.on {
		return plan
	}
	sites, err := s.chatPreviewSites(spec.proj, cfg, plan.label)
	if err != nil {
		log.Warn("the chat's preview cannot serve on this boot", "error", err)
		return plan
	}
	plan.sites = sites
	return plan
}

// chatPreviewSites resolves a chat's preview hostnames.
func (s *Service) chatPreviewSites(proj *project.Project, cfg *projconfig.Config, label string) ([]projconfig.ResolvedSite, error) {
	if cfg == nil || !cfg.Preview.Enabled() {
		return nil, errors.New("the kvarn.yml of the base commit declares no preview sites")
	}
	domain, err := s.previewDomain(proj)
	if err != nil {
		return nil, err
	}
	return cfg.Preview.ResolveSession(projconfig.HostVars{Session: label}, domain)
}

// chatPreviewRecord is the preview record of a chat that does not serve yet.
func chatPreviewRecord(spec jobSpec, branch string, sites []projconfig.ResolvedSite) *preview.Preview {
	return &preview.Preview{
		ID:                   preview.SessionPreviewID(spec.sessionID),
		Project:              spec.proj.Name,
		Ref:                  branch,
		InteractiveSessionID: spec.sessionID,
		State:                preview.StateStopped,
		Sites:                toPreviewSites(sites),
	}
}

// toPreviewSites converts resolved sites into the record's form.
func toPreviewSites(sites []projconfig.ResolvedSite) []preview.Site {
	out := make([]preview.Site, 0, len(sites))
	for _, site := range sites {
		out = append(out, preview.Site{Name: site.Name, Host: site.Host, Port: site.Port})
	}
	return out
}

// providerName names the VM provider for a message.
func (s *Service) providerName() string {
	if s.provider == nil {
		return "configured"
	}
	return s.provider.Name()
}

// newSessionLabel returns a random label for a chat's preview hostnames.
func newSessionLabel() string {
	b := make([]byte, sessionLabelLen)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = sessionLabelAlphabet[int(b[i])%len(sessionLabelAlphabet)]
	}
	return string(b)
}

// previewID is the ID of the chat's preview record.
func (r *interactiveRun) previewID() string { return preview.SessionPreviewID(r.id) }

// servesPreview reports whether the chat has a preview to bring up.
func (r *interactiveRun) servesPreview() bool {
	return r.spec.preview.on && len(r.previewSites) > 0
}

// Retry budget of the ready checks that ask whether the serve steps of a VM
// resumed from a snapshot still answer. Servers that ran before the suspend
// answer at once, so a short budget is enough, and a server that does not
// answer is started again sooner.
var (
	previewRecheckAttempts = 3
	previewRecheckInterval = time.Second
)

// previewMode says how much of a bring-up a chat preview needs.
type previewMode int

const (
	// previewFresh is for a VM on which nothing of the preview runs yet: the
	// preview setup steps, the serve steps and the ready checks.
	previewFresh previewMode = iota
	// previewRecheck is for a VM that this process resumed from a memory
	// snapshot. Its serve steps still run, so only the ready checks run; when
	// they fail, the serve steps start again.
	previewRecheck
	// previewRestart stops the serve steps and starts them again, then runs
	// the ready checks. The preview setup steps do not run again: what they
	// made is still in the VM.
	previewRestart
)

// previewBringUp is one bring-up of a chat preview. done is closed when it
// has returned, and err is then its outcome.
type previewBringUp struct {
	done chan struct{}
	err  error
}

// startPreview brings the chat's preview up on sb in the background. It does
// not hold up the turn or the resume that calls it, and a failure is reported
// as a PreviewEvent while the chat goes on. A bring-up that runs already is
// stopped first. It returns nil when the chat serves no preview.
//
// A first boot and a cold resume use previewFresh, a resume from a memory
// snapshot of this process previewRecheck, and a resume from a snapshot of
// another process previewRestart: the serve steps run in that guest, but
// their output and exits went to a process that is gone.
func (r *interactiveRun) startPreview(sb Sandbox, mode previewMode) *previewBringUp {
	if !r.servesPreview() {
		return nil
	}
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	r.stopPreviewBringUpLocked()
	if r.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(r.ctx)
	op := &previewBringUp{done: make(chan struct{})}
	r.mu.Lock()
	r.previewCancel, r.previewOp = cancel, op
	r.mu.Unlock()
	go func() {
		defer close(op.done)
		defer cancel()
		op.err = r.bringUpPreview(ctx, sb, mode)
	}()
	return op
}

// stopPreviewBringUpLocked stops the bring-up in progress and waits until it
// has returned, so nothing runs in the guest for the preview after this. The
// caller holds r.previewMu.
func (r *interactiveRun) stopPreviewBringUpLocked() {
	r.mu.Lock()
	cancel, op := r.previewCancel, r.previewOp
	r.previewCancel, r.previewOp = nil, nil
	r.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-op.done
}

// takeReplacedPreview returns what earlier instances left in the guest for
// the next bring-up: the serving half a suspend kept, and the stale shells.
// The run forgets both, so the caller owns them.
func (r *interactiveRun) takeReplacedPreview() (*previewInstance, []*previewInstance) {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept, stale := r.previewKept, r.previewStale
	r.previewKept, r.previewStale = nil, nil
	return kept, stale
}

// returnReplacedPreview gives back what a bring-up took and then neither
// used nor closed, because it was stopped first. The next bring-up, detach or
// end then decides about it, so no shell is lost from view while it is open.
func (r *interactiveRun) returnReplacedPreview(kept *previewInstance, stale []*previewInstance) {
	if kept == nil && len(stale) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.previewStale = append(r.previewStale, stale...)
	if kept == nil {
		return
	}
	if r.previewKept != nil && r.previewKept != kept {
		r.previewStale = append(r.previewStale, kept.shellOnly())
		return
	}
	r.previewKept = kept
}

// adoptPreviewShells records the preview shells that a snapshot of another
// process names, so the next bring-up on sb closes them. Without them, each
// restart of the orchestrator would leave one more shell open in the guest.
func (r *interactiveRun) adoptPreviewShells(sb Sandbox, shells []string) {
	vm, ok := sb.(borrowedVM)
	if !ok || len(shells) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, shell := range shells {
		if shell != "" {
			r.previewStale = append(r.previewStale, shellInstance(vm, r.previewID(), shell))
		}
	}
}

// previewShells are the IDs of the preview shells the guest can still have
// open: the kept half's and the stale ones. A snapshot records them, so a
// process that resumes it can close them.
func (r *interactiveRun) previewShells() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, inst := range append([]*previewInstance{r.previewKept}, r.previewStale...) {
		if inst == nil || inst.sandbox == nil {
			continue
		}
		if shell := inst.sandbox.GetShellSessionID(); shell != "" {
			out = append(out, shell)
		}
	}
	return out
}

// retirePreview closes each instance whose shell is in vm. An instance on
// another VM is only forgotten: a guest call cannot reach it.
func retirePreview(vm borrowedVM, instances ...*previewInstance) {
	for _, inst := range instances {
		if inst.onVM(vm) {
			inst.close()
		}
	}
}

// currentPreviewVM is the chat's VM in the form a preview uses, or nil when
// the chat has no VM now.
func (r *interactiveRun) currentPreviewVM() borrowedVM {
	r.mu.Lock()
	sb := r.sandbox
	r.mu.Unlock()
	vm, _ := sb.(borrowedVM)
	return vm
}

// bringUpPreview is the work of startPreview. It runs in a shell of its own,
// apart from the agent's shell, so the preview's ready checks never change
// the agent's working directory or wait behind its commands. The serve steps
// run as the guest's unprivileged user through the VM's process supervisor,
// the same way a ref preview runs them.
func (r *interactiveRun) bringUpPreview(ctx context.Context, sb Sandbox, mode previewMode) error {
	s, mgr, id := r.s, r.s.previews, r.previewID()
	logs := mgr.logBuffer(id)
	// Each instance this bring-up replaces closes its shell, unless a recheck
	// uses it again. What the bring-up has not used or closed when it stops
	// goes back to the run, so it is closed later and not lost.
	kept, stale := r.takeReplacedPreview()
	defer func() { r.returnReplacedPreview(kept, stale) }()
	switch mode {
	case previewFresh:
		logs.Reset()
	case previewRecheck:
		logs.Append("==> the chat resumed; checking that the preview still answers\n")
	case previewRestart:
		logs.Append("==> starting the serve steps again\n")
	}

	r.emitPreview(session.PreviewStarting, "")
	mgr.markSession(r.termCtx, id, preview.StateBooting, "")

	fail := func(err error) error {
		if ctx.Err() != nil {
			// The chat's VM is going away, or a newer bring-up took over;
			// whoever stopped this one records what happens to the preview.
			return err
		}
		r.log.Warn("the chat's preview did not start", "error", err)
		logs.Append(fmt.Sprintf("==> the preview did not start: %v\n", err))
		mgr.markSession(r.termCtx, id, preview.StateFailed, err.Error())
		r.emitPreview(session.PreviewFailed, err.Error())
		return err
	}

	if !mgr.enabled() {
		return fail(ErrPreviewsDisabled)
	}
	vm, ok := sb.(borrowedVM)
	if !ok || !vm.CanDialGuest() {
		return fail(fmt.Errorf("the %s VM provider cannot serve preview traffic: %w", s.providerName(), errors.ErrUnsupported))
	}

	if mode == previewFresh {
		// On a new VM, what earlier instances left went away with the VM
		// they ran on.
		retirePreview(vm, append(stale, kept)...)
		kept, stale = nil, nil
	}

	onPhase := func(msg string) { r.log.Debug("chat preview", "phase", msg) }
	if mode == previewRecheck && kept.onVM(vm) {
		// The kept half has the shell the serve steps were started from,
		// with the site URLs still exported into it.
		shell := kept.sandbox.GetShellSessionID()
		err := preview.CheckReady(ctx, vm.GetRunner(), shell, r.cfg.Preview.Ready,
			previewRecheckAttempts, previewRecheckInterval, nil)
		if err == nil && ctx.Err() == nil {
			if err := mgr.attachSession(r.termCtx, kept); err != nil {
				return fail(err)
			}
			sites := kept.sites
			kept = nil
			retirePreview(vm, stale...)
			stale = nil
			r.log.Info("the chat's preview answers after the resume", "hosts", hostsOf(sites))
			r.emitPreview(session.PreviewReady, "")
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logs.Append(fmt.Sprintf("==> the preview does not answer after the resume (%v); starting the serve steps again\n", err))
	}
	if mode != previewFresh {
		// Only one set of serve steps may run: they share the process IDs
		// and the ports.
		stopped := false
		old := mgr.takeSession(id)
		if old != nil {
			old.close()
			stopped = true
		}
		if kept != nil && kept != old && kept.onVM(vm) {
			if stopped {
				kept.shellOnly().close()
			} else {
				kept.close()
				stopped = true
			}
		}
		kept = nil
		if !stopped {
			stopCtx, cancel := context.WithTimeout(ctx, borrowedStopTimeout)
			err := preview.StopServices(stopCtx, vm.Processes(), r.cfg, id, preview.DefaultStopGrace)
			cancel()
			if err != nil {
				r.log.Warn("could not stop the chat preview's serve steps before a restart", "error", err)
			}
		}
		retirePreview(vm, stale...)
		stale = nil
	}

	shell, err := vm.GetRunner().CreateSession(ctx, &v1.CreateSessionRequest{WorkingDir: sb.GetWorkingDir()})
	if err != nil {
		return fail(fmt.Errorf("open the preview's shell: %w", err))
	}
	bs := &borrowedSandbox{vm: vm, shellSessionID: shell.SessionId}
	instance := &previewInstance{
		sandbox:   bs,
		sites:     toPreviewSites(r.previewSites),
		cfg:       r.cfg,
		borrowed:  true,
		previewID: id,
	}

	err = func() error {
		if mode == previewFresh {
			// $KVARN_PREVIEW_STATE_DIR must name a directory that exists. A
			// chat keeps nothing in it between VMs.
			if proxy := vm.BareRunner(); proxy != nil {
				if err := preview.PrepareStateDir(ctx, proxy); err != nil {
					return err
				}
			}
			if err := s.runPreviewSetup(ctx, bs, r.cfg, r.previewSites, logs, onPhase); err != nil {
				return err
			}
		} else if err := preview.ExportEnv(ctx, bs.GetRunner(), bs.GetShellSessionID(), preview.Env(previewURLs(r.previewSites))); err != nil {
			return err
		}
		if err := s.startPreviewServices(ctx, bs.Processes(), sb.GetWorkingDir(), r.cfg, r.previewSites, id, logs); err != nil {
			return err
		}
		return s.waitPreviewReady(ctx, bs, r.cfg, onPhase)
	}()
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		instance.startedAt = time.Now().UTC()
		err = mgr.attachSession(r.termCtx, instance)
	}
	if err != nil {
		// Serve steps that started stop again, so a failed preview does not
		// leave a server running beside the agent's work.
		instance.close()
		return fail(err)
	}
	r.log.Info("the chat's preview is ready", "hosts", hostsOf(instance.sites))
	r.emitPreview(session.PreviewReady, "")
	return nil
}

// detachPreview stops routing to the chat's preview because its VM goes
// away or is suspended. The record stays, so the chat's hostnames still show
// the holding page. The serving half is kept for a resume from a memory
// snapshot, which finds its serve steps still running and uses its shell
// again, so the shell stays open. When the VM goes away instead, the shell
// goes with it. A kept half from before is stale now: its serve steps are
// the ones the new half took over, so only its shell is left to close.
func (r *interactiveRun) detachPreview() {
	if !r.spec.preview.on {
		return
	}
	r.previewMu.Lock()
	r.stopPreviewBringUpLocked()
	kept := r.s.previews.detachSession(r.termCtx, r.previewID())
	r.mu.Lock()
	if kept != nil {
		if old := r.previewKept; old != nil && old != kept {
			r.previewStale = append(r.previewStale, old.shellOnly())
		}
		r.previewKept = kept
	}
	r.mu.Unlock()
	r.previewMu.Unlock()
	if len(r.previewSites) > 0 {
		r.emitPreview(session.PreviewStopped, "")
	}
}

// endPreview ends the chat's preview: the serve steps stop and the preview
// shells close while the VM is still up, and the record goes, which frees the
// hostnames. The caller runs it before it closes the VM.
func (r *interactiveRun) endPreview() {
	if !r.spec.preview.on {
		return
	}
	r.previewMu.Lock()
	r.stopPreviewBringUpLocked()
	kept, stale := r.takeReplacedPreview()
	r.s.previews.removeSession(r.termCtx, r.previewID())
	// The shells that no instance uses close while the VM still runs. A
	// suspended chat has no VM, and its snapshot goes with the chat.
	retirePreview(r.currentPreviewVM(), append(stale, kept)...)
	r.previewMu.Unlock()
	if len(r.previewSites) > 0 {
		r.emitPreview(session.PreviewStopped, "")
	}
}

// emitPreview reports the chat preview's state with its addresses.
func (r *interactiveRun) emitPreview(state session.PreviewEventState, errText string) {
	sites := make([]session.PreviewSite, 0, len(r.previewSites))
	for _, site := range r.previewSites {
		sites = append(sites, session.PreviewSite{Name: site.Name, URL: site.URL()})
	}
	r.s.sessionMgr.EmitEvent(r.termCtx, r.id, session.PreviewEvent{
		SessionID: r.id, State: state, Sites: sites, Error: errText,
	})
}

// agentPreview describes the chat's preview to the agent, or is nil when the
// chat serves none.
func (r *interactiveRun) agentPreview() *agent.ChatPreview {
	if !r.servesPreview() {
		return nil
	}
	return &agent.ChatPreview{Sites: r.agentPreviewSites(), Control: chatPreviewControl{r: r}}
}

// agentPreviewSites are the chat's preview addresses in the agent's form.
func (r *interactiveRun) agentPreviewSites() []agent.PreviewSite {
	out := make([]agent.PreviewSite, 0, len(r.previewSites))
	for _, site := range r.previewSites {
		out = append(out, agent.PreviewSite{Name: site.Name, URL: site.URL(), Port: site.Port})
	}
	return out
}

// previewProcessTimeout bounds the guest call that lists the serve steps for
// the agent's preview tool.
const previewProcessTimeout = 30 * time.Second

// chatPreviewControl is the agent's preview tool on the host. Its calls run
// inside a turn, on the tool call's goroutine: they never wait for the run's
// loop, and they hold r.mu only to read the current VM.
type chatPreviewControl struct {
	r *interactiveRun
}

var _ agent.PreviewControl = chatPreviewControl{}

// Status reports the preview's record and the serve steps the guest runs.
func (c chatPreviewControl) Status(ctx context.Context) (agent.PreviewStatus, error) {
	r := c.r
	st := agent.PreviewStatus{State: string(session.PreviewStopped), Sites: r.agentPreviewSites()}
	p, err := r.s.previews.Get(ctx, r.previewID())
	if err != nil {
		return st, fmt.Errorf("read the preview's record: %w", err)
	}
	switch {
	case p.State == preview.StateRunning && r.s.previews.IsLive(p.ID):
		st.State = string(session.PreviewReady)
	case p.State == preview.StateBooting:
		st.State = string(session.PreviewStarting)
	case p.State == preview.StateFailed:
		st.State = string(session.PreviewFailed)
		st.Error = p.Error
	}

	r.mu.Lock()
	sb := r.sandbox
	r.mu.Unlock()
	vm, ok := sb.(borrowedVM)
	if !ok || vm.Processes() == nil {
		return st, nil
	}
	listCtx, cancel := context.WithTimeout(ctx, previewProcessTimeout)
	defer cancel()
	resp, err := vm.Processes().ListProcesses(listCtx, &v1.ListProcessesRequest{})
	if err != nil {
		// The state is still worth having; the processes are what is unknown.
		r.log.Warn("could not list the chat preview's serve steps", "error", err)
		return st, nil
	}
	prefix := r.previewID() + "/serve-"
	for _, proc := range resp.Processes {
		if !strings.HasPrefix(proc.ProcessId, prefix) {
			continue
		}
		name := proc.Name
		if name == "" {
			name = proc.ProcessId
		}
		st.Processes = append(st.Processes, agent.PreviewProcess{Name: name, Running: proc.Running, ExitCode: proc.ExitCode})
	}
	return st, nil
}

// Logs returns the tail of the preview's log buffer.
func (c chatPreviewControl) Logs(_ context.Context, lines int) (string, error) {
	return c.r.s.previews.Logs(c.r.previewID(), lines), nil
}

// Restart starts the serve steps again on the chat's VM and waits for the
// outcome. The restart runs as a bring-up of its own and reports the same
// events. When ctx ends first, the restart goes on and reports itself.
func (c chatPreviewControl) Restart(ctx context.Context) (agent.PreviewStatus, error) {
	r := c.r
	r.mu.Lock()
	sb := r.sandbox
	r.mu.Unlock()
	if sb == nil {
		return agent.PreviewStatus{}, errors.New("the chat has no VM now")
	}
	if r.closing() {
		return agent.PreviewStatus{}, errRunClosing
	}
	op := r.startPreview(sb, previewRestart)
	if op == nil {
		return agent.PreviewStatus{}, errors.New("the chat serves no preview")
	}
	select {
	case <-op.done:
	case <-ctx.Done():
		return agent.PreviewStatus{}, fmt.Errorf("the restart goes on in the background: %w", ctx.Err())
	}
	st, err := c.Status(ctx)
	if op.err != nil && st.Error == "" {
		st.Error = op.err.Error()
	}
	return st, err
}
