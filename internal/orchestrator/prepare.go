package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/agent/repocontext"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/boottime"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/config/secret"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
	"github.com/aholstenson/kvarn/internal/logging"
	"github.com/aholstenson/kvarn/internal/nixpkgs"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	"github.com/aholstenson/kvarn/internal/preview"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/sandbox/cache"
	"github.com/aholstenson/kvarn/internal/scm"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
)

// preparedRun is a run brought to the point where the agent can start: the
// repository cloned, its kvarn.yml read, the mode settled, capacity reserved,
// the VM booted and the setup steps done.
//
// The caller owns everything in it from then on. It releases lease and closes
// sandbox when the run ends, and it owns cloneDir, which it gave to
// prepareRun in the first place.
type preparedRun struct {
	fr *resolvedForge
	// branch is the branch that was cloned: the pull request's head for a
	// continuation, the base branch otherwise.
	branch string
	cfg    *projconfig.Config
	mode   *coding.Mode
	// promptAttachments are the files the plan put into the first message,
	// and agentPrompt the task message that lists them.
	promptAttachments []attachment.File
	agentPrompt       string
	prBehavior        forgeconfig.Behavior
	// mergeBaseSHA is the base branch commit fetched into the clone for the
	// agent to merge, or empty when the run cannot merge.
	mergeBaseSHA string
	lease        scheduler.Lease
	rc           *repocontext.RepoContext
	sandbox      Sandbox
	// preview is a chat's preview decision with its addresses for this boot.
	// It is off for every run that is not a chat.
	preview chatPreviewPlan
	// git is the git endpoint that the VM serves as the guest's origin, or
	// nil when the run has none.
	git *gitRemote
}

// prepareOpts are the parts of preparation that differ between kinds of run.
type prepareOpts struct {
	// cloneDir is the empty directory the repository is cloned into. The caller
	// creates it and removes it, because only the caller knows how long the
	// clone has to live.
	cloneDir string
	// modeName is the mode the run asked for, never empty.
	modeName     string
	userDefaults modelcfg.Defaults
	// noMerge leaves the base branch out of a continuation's clone, so the
	// agent gets no merge tools.
	noMerge bool
	// git is the run's git endpoint. Its first refresh runs before the
	// boot, the VM serves its handler, and the guest's origin points at it.
	// A chat always has one. A batch run has one only when its mode writes
	// changes (see gitOnlyWhenWriting).
	git *gitRemote
	// gitOnlyWhenWriting drops git when the resolved mode does not write
	// changes. A read-only batch run makes no commits, so it gets no
	// endpoint. The mode is known only after the clone, so the caller
	// cannot decide this itself.
	gitOnlyWhenWriting bool

	// rehydrate boots a fresh VM for an interactive session from its durable
	// host clone instead of starting a run from the forge. Nil for a normal
	// start.
	rehydrate *rehydrateOpts

	// timing receives the boot phases. The caller that sets it reports the
	// boot. When it is nil, prepareRun measures a start itself and reports it
	// once the sandbox is ready.
	timing *boottime.Timeline
}

// rehydrateOpts are what a cold resume of an interactive session brings to
// prepareRun. cloneDir already holds the repository, and its HEAD names the
// commit the guest is to start from, so there is nothing to clone. The run
// already knows its config, its repository context and its first message.
//
// The clone's worktree is not the commit the guest starts from: the host
// never checks out a guest's commit (see bootOpts.cloneDir). Nothing here
// reads the worktree.
type rehydrateOpts struct {
	// cfg is the config the session resolved when it started. It is not read
	// again from the clone, whose kvarn.yml the agent may have changed.
	cfg *projconfig.Config
	// lease is capacity already reserved for the VM, or nil to acquire it.
	lease scheduler.Lease
	// priority is the scheduler priority used when lease is nil.
	priority int
	// attachments are every file the session delivered to the VM so far.
	attachments []session.Attachment
	// wip, when set, is a commit whose tree the guest's worktree gets after
	// the checkout of the clone's HEAD: the changes the agent had not
	// committed.
	wip string
}

// prepareRun does everything a run needs before its agent starts, in the
// order a run must do it. A one-shot job and an interactive session both start
// this way, so they cannot differ in how a repository, a mode or a VM is set
// up.
//
// An error is ready for failRun. prepareRun has already logged it and given
// back what it took: the staging slot, the lease and the VM. The clone
// directory is the caller's to remove.
func (s *Service) prepareRun(ctx context.Context, spec jobSpec, opts prepareOpts, log *slog.Logger) (*preparedRun, error) {
	sessionID := spec.sessionID
	proj := spec.proj
	modeName := opts.modeName
	cloneDir := opts.cloneDir

	// The branch to clone and work on: a continuation run picks up the pull
	// request's head branch, a fresh run starts from the base branch.
	branch := spec.baseBranch
	if spec.pr != nil {
		branch = spec.pr.headBranch
	}

	fr, err := s.resolveForge(ctx, proj)
	if err != nil {
		log.Error("failed to resolve forge", "forge", proj.Forge, "error", err)
		if opts.rehydrate != nil && opts.rehydrate.lease != nil {
			opts.rehydrate.lease.Release()
		}
		return nil, err
	}
	if opts.rehydrate != nil {
		return s.prepareRehydrate(ctx, spec, opts, fr, branch, log)
	}
	timing := opts.timing
	if timing == nil {
		timing = s.newStartTimeline(ctx, sessionID)
	}
	forgeCfg, forgeImpl, creds, cloneURL := fr.cfg, fr.impl, fr.creds, fr.cloneURL

	// The clone and the kvarn.yml read that follows it are bounded separately
	// from the capacity pool, which cannot account for them: the footprint
	// they resolve is the very thing the pool admits against.
	stopStaging := timing.Measure(boottime.Staging)
	releaseStaging, err := s.enterStaging(ctx, sessionID, log)
	stopStaging()
	if err != nil {
		log.Error("staging failed", "error", err)
		return nil, err
	}
	defer releaseStaging()

	log.Info("cloning repository", "url", gitscm.RedactURL(cloneURL), "branch", branch, "destination", cloneDir)
	s.sessionMgr.UpdateState(ctx, sessionID, session.StateCloning, "Cloning repository")
	cloneStart := time.Now()
	stopClone := timing.Measure(boottime.Clone)

	// Pick the SCM to use for cloning.
	var scmImpl scm.SCM
	if forgeImpl != nil {
		scmImpl = forgeImpl.SCM()
	} else {
		scmImpl = &gitscm.Git{}
	}

	cloneDepth := scm.DefaultCloneDepth
	if proj.CloneDepth != nil {
		cloneDepth = *proj.CloneDepth
	}
	wantSHA := ""
	if spec.pr != nil {
		wantSHA = spec.pr.headSHA
	}
	if !s.cloneViaMirror(ctx, proj, cloneURL, branch, cloneDir, cloneDepth, creds, wantSHA, log) {
		cloneOpts := scm.CloneOpts{
			URL:         cloneURL,
			Branch:      branch,
			Destination: cloneDir,
			Credentials: creds,
			Depth:       cloneDepth,
		}
		if err := scmImpl.Clone(ctx, cloneOpts); err != nil {
			log.Error("clone failed", "error", err)
			return nil, fmt.Errorf("clone repository: %w", err)
		}
	}
	stopClone()
	log.Info("clone complete", "duration", logging.Elapsed(cloneStart))
	stopConfig := timing.Measure(boottime.Config)

	// Load project config from cloned repo.
	cfg, err := projconfig.Load(cloneDir)
	if err != nil {
		log.Error("failed to load project config", "error", err)
		return nil, fmt.Errorf("load project config: %w", err)
	}

	// The repository is on disk, so its `modes:` block is finally readable and
	// the mode the submission asked for can be settled. Everything that reads a
	// mode's capabilities — the agent's toolset, whether validation runs, where
	// the result goes — happens below this point.
	mode, err := resolveRunMode(cfg, modeName, spec.modeSpec)
	if err != nil {
		log.Error("failed to resolve mode", "error", err)
		return nil, err
	}
	if err := checkModeFeasible(mode, spec.pr != nil, spec.interactive); err != nil {
		log.Error("mode cannot run from here", "error", err)
		return nil, err
	}
	if opts.gitOnlyWhenWriting && !mode.WritesChanges() {
		opts.git = nil
	}
	// Which attachments go into the first message is settled before the VM
	// boots, so a file the model refuses fails the run while that is cheap,
	// and the task message can say where each file is. A continuation lists
	// only its own request's files, which are the only ones its session holds.
	promptAttachments, err := s.planPromptAttachments(ctx, spec.attachments, spec.interactive)
	if err != nil {
		log.Error("attachments cannot go into the prompt", "error", err)
		return nil, err
	}
	spec.agentContext.Attachments = attachmentRefs(spec.attachments, promptAttachments)
	agentPrompt := mode.BuildPrompt(spec.agentContext)

	// Settle what this run's pull request, commit and comments will say. Both
	// the agent and the delivery read it, so it is resolved once, here, as soon
	// as the repository's own block and the chosen mode are both known.
	prBehavior := s.resolvePRBehavior(ctx, proj, forgeCfg, cfg, opts.userDefaults, mode.Name, log)

	// A chat decides here whether it serves a preview: the base commit's
	// kvarn.yml is readable now, and the decision sets the VM's egress.
	var previewPlan chatPreviewPlan
	if spec.interactive {
		previewPlan, err = s.decideChatPreview(ctx, spec, cfg, branch, log)
		if err != nil {
			log.Error("the chat's preview cannot be served", "error", err)
			return nil, err
		}
	}
	stopConfig()

	// A run on a pull request that may commit is the one that can be asked to
	// merge, so its base branch is fetched into the clone before the transfer
	// ships that clone into the VM. A read-only run skips the work: it has
	// nothing to merge with.
	//
	// A fork's base branch lives in another repository, so it is neither ours to
	// merge from nor pushable — but a fork never reaches here, because a pull
	// request from one is refused when the job is submitted.
	mergeBaseSHA := ""
	if spec.pr != nil && mode.WritesChanges() && !opts.noMerge {
		stopMergeBase := timing.Measure(boottime.MergeBase)
		mergeBaseSHA = s.prepareMergeBase(ctx, proj, cloneURL, cloneDir, branch, spec.baseBranch, creds, log)
		stopMergeBase()
	}
	// The branches of the git endpoint go into the clone before the
	// transfer, so the guest's first fetch from it only gets what changed
	// since.
	if opts.git != nil {
		stopMergeBase := timing.Measure(boottime.MergeBase)
		opts.git.populate(ctx)
		stopMergeBase()
	}

	// The footprint is known, so the clone permit has done its job. Handing it
	// back here rather than at the end of the run is the whole point: held
	// across the wait for capacity, the number of permits would cap the queue
	// instead of the clones.
	releaseStaging()

	stopAdmission := timing.Measure(boottime.Admission)
	lease, err := s.acquireRunLease(ctx, spec, cfg, modeName, jobPriority(proj, modeName), "", log)
	stopAdmission()
	if err != nil {
		return nil, err
	}

	// Load repo context (instructions + skills). Non-fatal on error.
	rc, err := repocontext.Load(cloneDir)
	if err != nil {
		log.Warn("failed to load repo context", "error", err)
		rc = &repocontext.RepoContext{}
	}

	sess, err := s.bootSandbox(ctx, spec, bootOpts{
		cloneDir:    cloneDir,
		cfg:         cfg,
		prBehavior:  prBehavior,
		attachments: spec.attachments,
		lease:       lease,
		timing:      timing,
		preview:     previewPlan,
		git:         opts.git,
	}, log)
	if err != nil {
		return nil, err
	}
	if opts.timing == nil {
		s.reportBoot(ctx, sessionID, proj.Name, boottime.KindStart, timing, log)
	}

	return &preparedRun{
		fr:                fr,
		branch:            branch,
		cfg:               cfg,
		mode:              mode,
		promptAttachments: promptAttachments,
		agentPrompt:       agentPrompt,
		prBehavior:        prBehavior,
		mergeBaseSHA:      mergeBaseSHA,
		lease:             lease,
		rc:                rc,
		sandbox:           sess,
		preview:           previewPlan,
		git:               opts.git,
	}, nil
}

// prepareRehydrate is prepareRun for a cold resume of an interactive session:
// the repository is the session's host clone and the config is the one the
// session started with, so it only reserves capacity, boots the VM from the
// clone and runs the setup steps. The state stays resuming throughout, with
// the progress in the message.
func (s *Service) prepareRehydrate(ctx context.Context, spec jobSpec, opts prepareOpts, fr *resolvedForge, branch string, log *slog.Logger) (*preparedRun, error) {
	rh := opts.rehydrate
	cfg := rh.cfg
	mode, err := resolveRunMode(cfg, opts.modeName, spec.modeSpec)
	if err != nil {
		if rh.lease != nil {
			rh.lease.Release()
		}
		return nil, err
	}
	prBehavior := s.resolvePRBehavior(ctx, spec.proj, fr.cfg, cfg, opts.userDefaults, mode.Name, log)

	lease := rh.lease
	if lease == nil {
		stopAdmission := opts.timing.Measure(boottime.Admission)
		lease, err = s.acquireRunLease(ctx, spec, cfg, opts.modeName, rh.priority, session.StateResuming, log)
		stopAdmission()
		if err != nil {
			return nil, err
		}
	}
	previewPlan := s.chatPreviewPlanFor(spec, cfg, log)
	sess, err := s.bootSandbox(ctx, spec, bootOpts{
		cloneDir:    opts.cloneDir,
		cfg:         cfg,
		prBehavior:  prBehavior,
		attachments: rh.attachments,
		lease:       lease,
		holdState:   session.StateResuming,
		timing:      opts.timing,
		preview:     previewPlan,
		git:         opts.git,
		restoreWIP:  rh.wip,
	}, log)
	if err != nil {
		return nil, err
	}
	return &preparedRun{
		fr:         fr,
		branch:     branch,
		cfg:        cfg,
		mode:       mode,
		prBehavior: prBehavior,
		lease:      lease,
		rc:         &repocontext.RepoContext{},
		sandbox:    sess,
		preview:    previewPlan,
		git:        opts.git,
	}, nil
}

// bootOpts are the inputs of bootSandbox.
type bootOpts struct {
	// cloneDir is the repository the VM gets. Only its .git is shipped, and
	// the guest checks out the commit that its HEAD names. The worktree is
	// the forge's checkout of a new clone, or for a cold resume of a chat a
	// stale one that is not shipped.
	cloneDir    string
	cfg         *projconfig.Config
	prBehavior  forgeconfig.Behavior
	attachments []session.Attachment
	// lease is the capacity the VM runs on. bootSandbox gives it back when
	// it fails.
	lease scheduler.Lease
	// holdState, when set, is the state shown during the boot in place of the
	// states a fresh run goes through.
	holdState session.State
	// timing receives the boot phases, or is nil.
	timing *boottime.Timeline
	// preview, when on, boots the VM of a chat that serves a preview: it gets
	// the `preview.network` egress, and the site URLs are in its environment.
	preview chatPreviewPlan
	// git, when set, is the run's git endpoint: the VM serves it on its
	// gateway, and the guest's origin points at it.
	git *gitRemote
	// restoreWIP, when set, is a commit whose tree the guest's worktree gets
	// after the checkout, before the setup steps run.
	restoreWIP string
}

// bootSandbox boots the run's VM from the clone and runs the setup steps.
func (s *Service) bootSandbox(ctx context.Context, spec jobSpec, opts bootOpts, log *slog.Logger) (Sandbox, error) {
	sessionID, proj, cfg := spec.sessionID, spec.proj, opts.cfg
	// Until the sandbox is handed over, a failure gives the lease back.
	handedOver := false
	defer func() {
		if !handedOver {
			opts.lease.Release()
		}
	}()

	secretEnv, network, err := s.runSecrets(ctx, proj, cfg, log)
	if err != nil {
		return nil, err
	}
	createOpts := s.createOpts
	createOpts.Network = network
	// Create the VM with the size that acquireRunLease leased for this cfg, so
	// the VM and the lease agree.
	runFootprint(cfg).applyTo(&createOpts)
	// The site URLs go into the VM's environment, so the agent's shells have
	// them as well as the serve steps.
	if opts.preview.on && len(opts.preview.sites) > 0 {
		if secretEnv == nil {
			secretEnv = map[string]string{}
		}
		for name, value := range preview.Env(previewURLs(opts.preview.sites)) {
			secretEnv[name] = value
		}
	}

	// The attachments' content is read only now, just before the VM boots, so
	// a job that waited in the backlog held none of it in memory.
	vmAttachments, err := loadAttachments(ctx, s.sessionMgr, opts.attachments,
		func(f attachment.File) bool { return f.Delivery.InVM() })
	if err != nil {
		log.Error("failed to read attachments", "error", err)
		return nil, err
	}

	// Boot VM, transfer files, configure firewall/tools/container.
	create := s.sandboxFactory
	if create == nil {
		create = defaultSandboxFactory
	}
	sess, err := create(ctx, sandbox.Opts{
		Provider:   s.provider,
		CreateOpts: createOpts,
		NixpkgsRev: nixpkgs.Shared().Rev,
		Config:     cfg,
		Transferer: s.transferer,
		SourceDir:  opts.cloneDir,
		// Ship the repository alone and let the guest write the files. For a
		// new clone the worktree is HEAD, so nothing is lost. For a cold
		// resume of a chat, this is what keeps the guest's commits out of a
		// checkout on the host.
		PristineClone: true,
		Preview:       opts.preview.on,
		// The same author the host commits and pushes under, so a commit the
		// guest makes — the merge the agent resolves, above all — is already
		// attributed correctly before the host rebuilds it.
		CommitIdentity: sandbox.Identity{
			Name:  opts.prBehavior.CommitAuthorName,
			Email: opts.prBehavior.CommitAuthorEmail,
		},
		WorkingDir:    s.workspaceDir,
		Registry:      s.registry,
		BridgeHandler: s.bridgeHandler,
		CacheProvider: s.cacheProvider,
		ProjectID:     cache.ProjectID(proj.RepoURL),
		Namespace:     s.cacheNamespace,
		Secrets:       secretEnv,
		Attachments:   vmAttachments,
		OnEvent:       s.makeEventAdapterHolding(ctx, sessionID, opts.holdState),
		Timing:        opts.timing,
		GitHandler:    opts.git.Handler(),
	})
	if err != nil {
		log.Error("sandbox start failed", "error", err)
		return nil, err
	}
	// The uncommitted changes go back before anything else reads the
	// workspace. HEAD and the index stay at the checkout, so git status in
	// the guest shows them as changes again.
	if opts.restoreWIP != "" {
		if err := sandbox.RestoreWIP(ctx, bareRunner(sess), sess.GetWorkingDir(), opts.restoreWIP); err != nil {
			log.Error("could not restore the uncommitted changes", "error", err)
			sess.Close()
			return nil, err
		}
	}
	// The checkout is done, so the guest repository can get its origin.
	if opts.git != nil {
		configureGuestRemote(ctx, sess, log)
	}

	// Run setup steps.
	if cfg != nil && (len(cfg.Setup.Steps) > 0 || len(cfg.Setup.HealthChecks) > 0) {
		log.Info("running setup steps")
		state := session.StateSetup
		if opts.holdState != "" {
			state = opts.holdState
		}
		s.sessionMgr.UpdateState(ctx, sessionID, state, "Running setup")

		onStepDone := s.makeStepCallback(ctx, sessionID)
		onOutput := s.makeOutputCallback(ctx, sessionID)
		stopSetup := opts.timing.Measure(boottime.Setup)
		_, err := sess.RunSetup(ctx, cfg, onStepDone, onOutput)
		stopSetup()
		if err != nil {
			log.Error("setup failed", "error", err)
			sess.Close()
			return nil, fmt.Errorf("setup: %w", err)
		}
		log.Info("setup complete")
	}

	handedOver = true
	return sess, nil
}

// runSecrets resolves the secrets declared in kvarn.yml and the host side of
// the VM network that serves them. env-typed secrets become real env vars in
// the VM; managed secrets are exposed as per-job placeholders that the egress
// proxy substitutes for the real value (per scheme) just before the request
// leaves the host. A VM that boots and a VM that resumes from a snapshot both
// get their network from here, so the two cannot differ.
func (s *Service) runSecrets(ctx context.Context, proj *project.Project, cfg *projconfig.Config, log *slog.Logger) (map[string]string, vm.NetworkConfig, error) {
	network := s.createOpts.Network
	if cfg == nil || len(cfg.Secrets) == 0 {
		return nil, network, nil
	}
	secretEnv, managed, err := secret.Resolve(ctx, s.secretStore, proj.Name, secretRefs(cfg.Secrets))
	if err != nil {
		log.Error("failed to resolve secrets", "error", err)
		return nil, vm.NetworkConfig{}, err
	}
	if len(managed) > 0 {
		network.SecretInjector = egressproxy.NewPlaceholderInjector(managedSecrets(managed), log)
	}
	return secretEnv, network, nil
}

// resumeNetwork builds the host side of the network for a VM that resumes
// from a memory snapshot: the same secrets, allowlist and aliases the VM
// booted with.
func (s *Service) resumeNetwork(ctx context.Context, spec jobSpec, cfg *projconfig.Config, gitHandler http.Handler, log *slog.Logger) (vm.NetworkConfig, error) {
	_, network, err := s.runSecrets(ctx, spec.proj, cfg, log)
	if err != nil {
		return vm.NetworkConfig{}, err
	}
	createOpts := s.createOpts
	createOpts.Network = network
	return sandbox.ResumeNetwork(ctx, sandbox.Opts{
		CreateOpts: createOpts,
		NixpkgsRev: nixpkgs.Shared().Rev,
		Config:     cfg,
		// The stored decision, as at the first boot, so the allowlist keeps
		// the preview rules the guest booted with.
		Preview: spec.preview.on,
		OnEvent: s.makeEventAdapter(ctx, spec.sessionID),
		// The handler of the chat's git endpoint, which a snapshot cannot
		// hold: the resumed guest's origin points at the gateway already.
		GitHandler: gitHandler,
	})
}

// acquireRunLease reserves the capacity the run's VM needs, waiting in the
// admission queue when the host is full. The footprint is runFootprint(cfg),
// the same value bootSandbox creates the VM with, so the scheduler accounts
// for what actually runs.
//
// priority ranks the request in the queue. waitState is the state shown while
// the request waits; empty shows session.StateQueued.
func (s *Service) acquireRunLease(ctx context.Context, spec jobSpec, cfg *projconfig.Config, modeName string, priority int, waitState session.State, log *slog.Logger) (scheduler.Lease, error) {
	if waitState == "" {
		waitState = session.StateQueued
	}
	sessionID := spec.sessionID
	proj := spec.proj
	fp := runFootprint(cfg)
	cpuCount, memBytes, diskBytes := fp.cpus, fp.memBytes, fp.diskBytes
	// Caps are read here, per job, so an operator's edit applies to the next
	// job without a restart — the same hot-reload the stores give everything
	// else. They then travel with the request, keeping the scheduler's policy
	// free of config reads while it holds its lock.
	projLimits, keyLim, err := s.resolveJobLimits(ctx, proj, spec.keyID)
	if err != nil {
		log.Error("failed to resolve tenant limits", "error", err)
		return nil, err
	}
	admitReq := scheduler.Request{
		CPUMillis:     uint64(cpuCount) * 1000,
		MemBytes:      memBytes,
		DiskBytes:     uint64(diskBytes),
		Tenant:        scheduler.Tenant{Project: proj.Name, KeyID: spec.keyID},
		Priority:      priority,
		ProjectLimits: projLimits,
		KeyLimits:     keyLim,
		OnWait: func(e scheduler.WaitEvent) {
			need := fmt.Sprintf("need %d vCPU / %s memory / %s disk",
				cpuCount, formatBytes(memBytes), formatBytes(uint64(diskBytes)))
			if e.HostDiskLow {
				// Free capacity is not the reason here and reporting it would
				// send whoever reads this looking in the wrong place.
				s.sessionMgr.UpdateState(ctx, sessionID, waitState,
					fmt.Sprintf("Position %d in queue; host disk below reserve, admission paused (%s)",
						e.Position, need))
				return
			}
			s.sessionMgr.UpdateState(ctx, sessionID, waitState,
				fmt.Sprintf("Position %d in queue; %s", e.Position, need))
			if !e.Free.Fits(e.Need) {
				// Capacity is what this request waits for, so an interactive
				// session that only waits for its user can give some back.
				s.notePressure(e.Need, sessionID)
			}
		},
	}
	admitStart := time.Now()
	lease, err := s.scheduler.Acquire(ctx, admitReq)
	if err != nil {
		if errors.Is(err, scheduler.ErrTooLarge) {
			log.Error("job exceeds scheduler capacity", "error", err)
			s.instruments.RecordAdmissionDenied(ctx, proj.Name, "too_large")
			return nil, fmt.Errorf("scheduler: job %d vCPU / %s memory / %s disk exceeds host capacity",
				cpuCount, formatBytes(memBytes), formatBytes(uint64(diskBytes)))
		}
		if errors.Is(err, scheduler.ErrExceedsLimit) {
			// Queueing would hide a misconfiguration behind a job that never
			// starts, so this fails now and names the limit.
			log.Error("job exceeds a configured tenant limit", "error", err)
			s.instruments.RecordAdmissionDenied(ctx, proj.Name, "exceeds_limit")
			return nil, fmt.Errorf(
				"scheduler: job %d vCPU / %s memory / %s disk exceeds a configured limit: %w",
				cpuCount, formatBytes(memBytes), formatBytes(uint64(diskBytes)), err)
		}
		if errors.Is(err, scheduler.ErrQueueFull) {
			// Backpressure, not a bad job: the same request would be taken
			// against a shorter queue, so the message says to retry.
			log.Warn("admission queue full", "error", err)
			s.instruments.RecordAdmissionDenied(ctx, proj.Name, "queue_full")
			return nil, errors.New("scheduler: admission queue is full; retry when the host has caught up")
		}
		log.Error("admission failed", "error", err)
		return nil, fmt.Errorf("admission: %w", err)
	}

	waited := time.Since(admitStart)
	s.instruments.RecordAdmissionWait(ctx, proj.Name, coding.MetricsModeLabel(modeName), waited.Seconds())
	// The histogram gets every job; the log line is only for a wait an
	// operator would be looking into by hand — "why did this one take so long
	// to start" — which matches how every other wait here is logged.
	if waited > time.Second {
		log.Info("admitted after waiting for capacity", "duration", logging.Elapsed(admitStart))
	}
	return lease, nil
}

// loadUserDefaults reads the user-level defaults, falling back to the
// built-ins when they cannot be read.
func (s *Service) loadUserDefaults(ctx context.Context, log *slog.Logger) modelcfg.Defaults {
	if s.defaultsStore == nil {
		return modelcfg.Defaults{}
	}
	d, err := s.defaultsStore.Defaults(ctx)
	if err != nil {
		log.Warn("failed to load user defaults; using built-in fallbacks", "error", err)
		return modelcfg.Defaults{}
	}
	return d
}
