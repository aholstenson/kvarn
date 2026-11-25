package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/agent/repocontext"
	"github.com/aholstenson/kvarn/internal/attachment"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
	"github.com/aholstenson/kvarn/internal/config/secret"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
	"github.com/aholstenson/kvarn/internal/logging"
	"github.com/aholstenson/kvarn/internal/nixpkgs"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/sandbox/cache"
	"github.com/aholstenson/kvarn/internal/scm"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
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
		return nil, err
	}
	forgeCfg, forgeImpl, creds, cloneURL := fr.cfg, fr.impl, fr.creds, fr.cloneURL

	// The clone and the kvarn.yml read that follows it are bounded separately
	// from the capacity pool, which cannot account for them: the footprint
	// they resolve is the very thing the pool admits against.
	releaseStaging, err := s.enterStaging(ctx, sessionID, log)
	if err != nil {
		log.Error("staging failed", "error", err)
		return nil, err
	}
	defer releaseStaging()

	log.Info("cloning repository", "url", gitscm.RedactURL(cloneURL), "branch", branch, "destination", cloneDir)
	s.sessionMgr.UpdateState(ctx, sessionID, session.StateCloning, "Cloning repository")
	cloneStart := time.Now()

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
	log.Info("clone complete", "duration", logging.Elapsed(cloneStart))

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
	// Which attachments go into the first message is settled before the VM
	// boots, so a file the model refuses fails the run while that is cheap,
	// and the task message can say where each file is. A continuation lists
	// only its own request's files, which are the only ones its session holds.
	promptAttachments, err := s.planPromptAttachments(ctx, spec.attachments)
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
		mergeBaseSHA = s.prepareMergeBase(ctx, proj, cloneURL, cloneDir, branch, spec.baseBranch, creds, log)
	}

	// The footprint is known, so the clone permit has done its job. Handing it
	// back here rather than at the end of the run is the whole point: held
	// across the wait for capacity, the number of permits would cap the queue
	// instead of the clones.
	releaseStaging()

	lease, err := s.acquireRunLease(ctx, spec, cfg, modeName, log)
	if err != nil {
		return nil, err
	}
	// Until the run is handed over, a failure below gives the lease back.
	handedOver := false
	defer func() {
		if !handedOver {
			lease.Release()
		}
	}()

	// Load repo context (instructions + skills). Non-fatal on error.
	rc, err := repocontext.Load(cloneDir)
	if err != nil {
		log.Warn("failed to load repo context", "error", err)
		rc = &repocontext.RepoContext{}
	}

	// Resolve secrets declared in kvarn.yml. env-typed secrets become real
	// env vars in the VM; managed secrets are exposed as per-job placeholders
	// that the egress proxy substitutes for the real value (per scheme) just
	// before the request leaves the host.
	var secretEnv map[string]string
	var managed map[string]secret.Managed
	if cfg != nil && len(cfg.Secrets) > 0 {
		secretEnv, managed, err = secret.Resolve(ctx, s.secretStore, proj.Name, secretRefs(cfg.Secrets))
	}
	if err != nil {
		log.Error("failed to resolve secrets", "error", err)
		return nil, err
	}

	createOpts := s.createOpts
	if len(managed) > 0 {
		createOpts.Network.SecretInjector = egressproxy.NewPlaceholderInjector(managedSecrets(managed), log)
	}

	// The attachments' content is read only now, just before the VM boots, so
	// a job that waited in the backlog held none of it in memory.
	vmAttachments, err := loadAttachments(ctx, s.sessionMgr, spec.attachments,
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
		SourceDir:  cloneDir,
		// The clone is untouched at this point, so its worktree is exactly
		// HEAD: ship the repository alone and let the guest write the files.
		PristineClone: true,
		// The same author the host commits and pushes under, so a commit the
		// guest makes — the merge the agent resolves, above all — is already
		// attributed correctly before the host rebuilds it.
		CommitIdentity: sandbox.Identity{
			Name:  prBehavior.CommitAuthorName,
			Email: prBehavior.CommitAuthorEmail,
		},
		WorkingDir:    s.workspaceDir,
		Registry:      s.registry,
		BridgeHandler: s.bridgeHandler,
		CacheProvider: s.cacheProvider,
		ProjectID:     cache.ProjectID(proj.RepoURL),
		Namespace:     s.cacheNamespace,
		Secrets:       secretEnv,
		Attachments:   vmAttachments,
		OnEvent:       s.makeEventAdapter(ctx, sessionID),
	})
	if err != nil {
		log.Error("sandbox start failed", "error", err)
		return nil, err
	}

	// Run setup steps.
	if cfg != nil && (len(cfg.Setup.Steps) > 0 || len(cfg.Setup.HealthChecks) > 0) {
		log.Info("running setup steps")
		s.sessionMgr.UpdateState(ctx, sessionID, session.StateSetup, "Running setup")

		onStepDone := s.makeStepCallback(ctx, sessionID)
		onOutput := s.makeOutputCallback(ctx, sessionID)
		if _, err := sess.RunSetup(ctx, cfg, onStepDone, onOutput); err != nil {
			log.Error("setup failed", "error", err)
			sess.Close()
			return nil, fmt.Errorf("setup: %w", err)
		}
		log.Info("setup complete")
	}

	handedOver = true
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
	}, nil
}

// acquireRunLease reserves the capacity the run's VM needs, waiting in the
// admission queue when the host is full. The footprint matches what
// sandbox.Start will request, so the scheduler accounts for what actually
// runs.
func (s *Service) acquireRunLease(ctx context.Context, spec jobSpec, cfg *projconfig.Config, modeName string, log *slog.Logger) (scheduler.Lease, error) {
	sessionID := spec.sessionID
	proj := spec.proj
	cpuCount := uint(0)
	memBytes := uint64(0)
	diskBytes := int64(0)
	if cfg != nil {
		cpuCount = cfg.CPUs()
		memBytes = cfg.MemoryBytes()
		diskBytes = cfg.DiskSizeBytes()
	}
	if cpuCount == 0 {
		cpuCount = projconfig.DefaultCPUs
	}
	if memBytes == 0 {
		memBytes = projconfig.DefaultMemory
	}
	if diskBytes == 0 {
		diskBytes = projconfig.DefaultDiskSize
	}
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
		Priority:      jobPriority(proj, modeName),
		ProjectLimits: projLimits,
		KeyLimits:     keyLim,
		OnWait: func(e scheduler.WaitEvent) {
			need := fmt.Sprintf("need %d vCPU / %s memory / %s disk",
				cpuCount, formatBytes(memBytes), formatBytes(uint64(diskBytes)))
			if e.HostDiskLow {
				// Free capacity is not the reason here and reporting it would
				// send whoever reads this looking in the wrong place.
				s.sessionMgr.UpdateState(ctx, sessionID, session.StateQueued,
					fmt.Sprintf("Position %d in queue; host disk below reserve, admission paused (%s)",
						e.Position, need))
				return
			}
			s.sessionMgr.UpdateState(ctx, sessionID, session.StateQueued,
				fmt.Sprintf("Position %d in queue; %s", e.Position, need))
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
