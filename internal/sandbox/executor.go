package sandbox

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/bmatcuk/doublestar/v4"
)

// StepResult captures the outcome of a single step execution.
type StepResult struct {
	Name     string
	ExitCode int32
	Stdout   string
	Stderr   string
	Skipped  bool  // true if the step did not run; SkipReason says why
	TimedOut bool  // true if the step ran past its timeout and was killed
	Err      error // non-nil if the RPC itself failed
	// SkipReason says why a skipped step did not run. Empty means the
	// step's paths matched none of the changed files.
	SkipReason string
	// Prompt marks the result of a prompt step. Its verdict is reported as
	// exit code 0 (pass) or 1 (fail), so everything that grades a step by its
	// exit code grades a prompt step the same way, and Stdout holds the
	// findings behind the verdict.
	Prompt bool
}

// SkipReasonRequiredFailed is the SkipReason of a prompt step that did not run
// because a required command step failed. A prompt step costs model tokens, and
// a change that does not pass its own commands has to change again before
// anything an agent says about it is still true.
const SkipReasonRequiredFailed = "a required step failed"

// SkipReasonNoJudge is the SkipReason of a prompt step that did not run because
// the caller has no agent to judge it, such as `kvarn local test`.
const SkipReasonNoJudge = "no agent to check prompt steps"

// PromptVerdict is what a judge decides about one prompt step.
type PromptVerdict struct {
	Passed bool
	// Findings is the evidence behind the verdict, written for the agent that
	// has to act on it.
	Findings string
}

// PromptJudge checks the workspace against one prompt step. An error means no
// verdict was reached. An error that wraps ErrPromptTimeout fails the step;
// any other error stops validation. See RunValidation.
type PromptJudge func(ctx context.Context, step project.Step) (PromptVerdict, error)

// ErrPromptTimeout marks a prompt check that ran past its step's timeout. It
// fails the step the same way a command that runs past its timeout does,
// because the change can be the cause: a page that never loads keeps the
// check waiting as surely as it keeps a test waiting.
var ErrPromptTimeout = errors.New("the check ran past its timeout before it reached a verdict")

// failure describes why a step did not pass, for a message naming it. It is
// empty for a step that succeeded.
func (r StepResult) failure() string {
	switch {
	case r.TimedOut:
		return "timed out"
	case r.ExitCode != 0:
		return fmt.Sprintf("failed with exit code %s", formatExitCode(r.ExitCode))
	default:
		return ""
	}
}

// SetupResult captures the outcome of all setup steps and health checks.
type SetupResult struct {
	Steps        []StepResult
	HealthChecks []StepResult
}

// ValidationResult captures the outcome of all validation steps.
type ValidationResult struct {
	Required       []StepResult
	Advisory       []StepResult
	RequiredPassed bool
}

// OnStepDone is called after each step executes, for event emission.
type OnStepDone func(result StepResult, phase string)

// OnOutput is called with incremental stdout/stderr output from a running step.
type OnOutput func(stepName string, phase string, stdout string, stderr string)

// RunSetup executes setup steps followed by health checks.
// Setup short-circuits on the first failing step. Health checks run only if all setup steps pass.
func RunSetup(ctx context.Context, runner RunnerProxy, cfg *project.Config, sessionID string, onDone OnStepDone, onOutput OnOutput) (*SetupResult, error) {
	result := &SetupResult{}

	if cfg == nil {
		return result, nil
	}

	for _, step := range cfg.Setup.Steps {
		// Attempt the step up to 1+retry times. Each failed attempt is retried
		// silently; only the final result is recorded and reported.
		maxAttempts := 1 + int(step.Retry)
		var sr StepResult
		for attempt := 0; attempt < maxAttempts; attempt++ {
			sr = execStep(ctx, runner, step, sessionID, makeOutputCallback(onOutput, step.Name, "setup"))
			if sr.Err == nil && sr.ExitCode == 0 {
				break // success; no need to retry
			}
		}
		result.Steps = append(result.Steps, sr)
		if onDone != nil {
			onDone(sr, "setup")
		}
		if sr.Err != nil {
			return result, fmt.Errorf("setup step %q: %w", step.Name, sr.Err)
		}
		if why := sr.failure(); why != "" {
			return result, fmt.Errorf("setup step %q %s", step.Name, why)
		}
	}

	for _, step := range cfg.Setup.HealthChecks {
		sr := execStep(ctx, runner, step, sessionID, makeOutputCallback(onOutput, step.Name, "health_check"))
		result.HealthChecks = append(result.HealthChecks, sr)
		if onDone != nil {
			onDone(sr, "health_check")
		}
		if sr.Err != nil {
			return result, fmt.Errorf("health check %q: %w", step.Name, sr.Err)
		}
		if why := sr.failure(); why != "" {
			return result, fmt.Errorf("health check %q %s", step.Name, why)
		}
	}

	return result, nil
}

// RunValidation executes required and advisory validation steps.
// Required steps all run even if one fails. Advisory steps always run.
//
// Command steps run before prompt steps, and prompt steps run only when every
// required command step passed: a prompt step is an agent's judgement and costs
// model tokens, so it waits until the cheap checks agree the change is worth
// judging. A nil judge skips every prompt step. Results keep the order the
// steps were declared in, whatever order they ran in.
//
// A judge error other than a timeout stops validation and is returned. It
// means the check did not run — the model could not be reached, or the
// workspace could not be put back after it — and the coding agent cannot fix
// either, so another agent pass would only spend money. Returning the error
// also keeps the run from being delivered, which matters when the workspace
// may still hold what the check wrote.
//
// changedFiles gates the steps that declare paths. A nil list means the caller
// has no diff to gate on — a read-only run that was never going to write one,
// or `kvarn test` running the suite outright — and every step runs. An empty
// non-nil list is a real "nothing changed", which skips them.
func RunValidation(ctx context.Context, runner RunnerProxy, cfg *project.Config, sessionID string, changedFiles []string, judge PromptJudge, onDone OnStepDone, onOutput OnOutput) (*ValidationResult, error) {
	result := &ValidationResult{
		RequiredPassed: true,
	}

	if cfg == nil {
		return result, nil
	}

	const (
		phaseRequired = "validation_required"
		phaseAdvisory = "validation_advisory"
	)
	report := func(sr StepResult, phase string) StepResult {
		if onDone != nil {
			onDone(sr, phase)
		}
		return sr
	}
	runCommands := func(steps []project.Step, phase string) []StepResult {
		results := make([]StepResult, len(steps))
		for i, step := range steps {
			if step.IsPrompt() {
				continue
			}
			if !shouldRun(step, changedFiles) {
				results[i] = report(StepResult{Name: step.Name, Skipped: true}, phase)
				continue
			}
			results[i] = report(execStep(ctx, runner, step, sessionID, makeOutputCallback(onOutput, step.Name, phase)), phase)
		}
		return results
	}
	runPrompts := func(steps []project.Step, results []StepResult, phase string) error {
		for i, step := range steps {
			if !step.IsPrompt() {
				continue
			}
			sr := StepResult{Name: step.Name, Prompt: true}
			switch {
			case !shouldRun(step, changedFiles):
				sr.Skipped = true
			case judge == nil:
				sr.Skipped, sr.SkipReason = true, SkipReasonNoJudge
			case !result.RequiredPassed:
				sr.Skipped, sr.SkipReason = true, SkipReasonRequiredFailed
			default:
				var err error
				sr, err = judgeStep(ctx, judge, step, makeOutputCallback(onOutput, step.Name, phase))
				results[i] = report(sr, phase)
				if err != nil {
					return err
				}
				continue
			}
			results[i] = report(sr, phase)
		}
		return nil
	}

	result.Required = runCommands(cfg.Validation.Required, phaseRequired)
	result.RequiredPassed = allPassed(result.Required)
	err := runPrompts(cfg.Validation.Required, result.Required, phaseRequired)
	result.RequiredPassed = allPassed(result.Required)
	if err != nil {
		return result, err
	}

	result.Advisory = runCommands(cfg.Validation.Advisory, phaseAdvisory)
	if err := runPrompts(cfg.Validation.Advisory, result.Advisory, phaseAdvisory); err != nil {
		return result, err
	}

	return result, nil
}

// allPassed reports whether no step in results failed. A step that has not run
// yet, or was skipped, has not failed.
func allPassed(results []StepResult) bool {
	for _, sr := range results {
		if sr.Err != nil || sr.ExitCode != 0 {
			return false
		}
	}
	return true
}

// judgeStep runs one prompt step through judge and turns the verdict into a
// step result. The findings are also sent as output, so a watcher sees them
// the same way it sees what a command printed. A judge error is sent as
// stderr for the same reason: it is the only reason the step failed.
//
// The returned error is non-nil when the judge failed for a reason other than
// a timeout; RunValidation stops on it.
func judgeStep(ctx context.Context, judge PromptJudge, step project.Step, onOutput OutputCallback) (StepResult, error) {
	sr := StepResult{Name: step.Name, Prompt: true}
	verdict, err := judge(ctx, step)
	if errors.Is(err, ErrPromptTimeout) {
		sr.TimedOut = true
		sr.ExitCode = 1
		sr.Stdout = err.Error()
		if onOutput != nil {
			onOutput(sr.Stdout+"\n", "")
		}
		return sr, nil
	}
	if err != nil {
		sr.Err = err
		sr.Stderr = err.Error()
		if onOutput != nil {
			onOutput("", sr.Stderr+"\n")
		}
		return sr, fmt.Errorf("prompt step %q: %w", step.Name, err)
	}
	if !verdict.Passed {
		sr.ExitCode = 1
	}
	sr.Stdout = verdict.Findings
	if onOutput != nil && verdict.Findings != "" {
		onOutput(verdict.Findings+"\n", "")
	}
	return sr, nil
}

// ChangedFiles runs `git diff --name-only <base>` on the VM and returns the
// list of changed file paths. The list is never nil: a run that changed nothing
// has answered the question, which is not the same as not being asked, and only
// the second means "run every step" to shouldRun.
//
// See BaseRef for why the comparison is against a recorded base rather than
// HEAD.
func ChangedFiles(ctx context.Context, runner RunnerProxy, workspaceDir string, baseRef string) ([]string, error) {
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:    "git",
		Args:       []string{"diff", "--name-only", BaseRef(baseRef)},
		WorkingDir: workspaceDir,
	})
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}

	return parseFileList(resp.Stdout), nil
}

// BaseRef resolves the revision a workspace's changes are measured against.
// The base is the commit the workspace was created at, not HEAD: agents are
// free to commit inside the VM, and against HEAD everything they committed
// would read as "no changes" and never leave the sandbox. An empty base means
// the commit could not be resolved (no repository, or no commits yet), and
// HEAD is then the only ref there is.
func BaseRef(baseRef string) string {
	if baseRef == "" {
		return "HEAD"
	}
	return baseRef
}

// ResolveBaseCommit reads the commit a freshly prepared workspace sits at, to
// be passed back as the baseRef of later change detection. It returns "" when
// the workspace is not a git repository or has no commits yet, which callers
// treat as "compare against HEAD".
func ResolveBaseCommit(ctx context.Context, runner RunnerProxy, workspaceDir string) string {
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:    "git",
		Args:       []string{"rev-parse", "HEAD"},
		WorkingDir: workspaceDir,
	})
	if err != nil || resp.ExitCode != 0 {
		return ""
	}
	return strings.TrimSpace(resp.Stdout)
}

// shouldRun returns true if the step should execute given the changed files.
// A step that declares no paths always runs, and so does every step when there
// is no diff to gate on: a nil changedFiles is "the caller cannot say", and
// silently skipping the path-scoped steps there would report a green result for
// a suite that never ran. Otherwise the step runs when any changed file matches
// one of its doublestar patterns.
func shouldRun(s project.Step, changedFiles []string) bool {
	if len(s.Paths) == 0 || changedFiles == nil {
		return true
	}

	for _, cf := range changedFiles {
		for _, pattern := range s.Paths {
			matched, _ := doublestar.Match(pattern, cf)
			if matched {
				return true
			}
		}
	}

	return false
}

func execStep(ctx context.Context, runner RunnerProxy, step project.Step, sessionID string, onOutput OutputCallback) StepResult {
	cmd := step.Run
	if step.WorkingDir != "" {
		cmd = fmt.Sprintf("cd %s && %s", shellQuote(step.WorkingDir), step.Run)
	}

	resp, err := runner.SessionExec(ctx, &v1.SessionExecRequest{
		SessionId:      sessionID,
		Command:        cmd,
		TimeoutSeconds: step.Timeout.Seconds(),
	}, onOutput)
	if err != nil {
		return StepResult{
			Name: step.Name,
			Err:  err,
		}
	}

	return StepResult{
		Name:     step.Name,
		ExitCode: resp.ExitCode,
		Stdout:   resp.Stdout,
		Stderr:   resp.Stderr,
		TimedOut: resp.TimedOut,
	}
}

// makeOutputCallback wraps an OnOutput callback into an OutputCallback
// with step name and phase baked in.
func makeOutputCallback(onOutput OnOutput, stepName string, phase string) OutputCallback {
	if onOutput == nil {
		return nil
	}
	return func(stdout, stderr string) {
		onOutput(stepName, phase, stdout, stderr)
	}
}

// formatExitCode returns a human-readable description of the exit code.
// Signal-killed processes (128+signal) include the signal name.
func formatExitCode(code int32) string {
	if code > 128 && code < 256 {
		sig := syscall.Signal(code - 128)
		name := sig.String()
		// Signal.String() returns "signal N" for unknown signals;
		// only include it if we got a real name.
		if !strings.HasPrefix(name, "signal ") {
			return fmt.Sprintf("%d (signal: %s)", code, name)
		}
	}
	return fmt.Sprintf("%d", code)
}

// shellQuote wraps s in single quotes, escaping any embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// The complete set of modes git can record for a blob in a tree. Git tracks
// only the executable bit for regular files, so nothing else can appear.
const (
	gitModeRegular    = "100644"
	gitModeExecutable = "100755"
	gitModeSymlink    = "120000"
	gitModeSubmodule  = "160000"
)

// changedEntry is the post-image side of one `git diff --raw` record: where
// the entry lives, what git says it is, and the blob holding its content.
type changedEntry struct {
	path string // repository-relative path
	mode string // one of the gitMode* constants
	blob string // post-image blob hash
}

// ExtractChanges copies changed files from the VM workspace back to destDir.
// It stages all changes, diffs against baseRef (see BaseRef), then recreates
// each entry in destDir with the mode git recorded for it and removes the paths
// that went away. destDir is expected to hold the pre-image (a clone at the same
// base commit), so the result is a worktree that git sees as exactly the VM's
// diff.
//
// The content of each entry comes from the blob that the diff names, never
// from the worktree path: see stagedBlobs.
func ExtractChanges(ctx context.Context, runner RunnerProxy, workspaceDir string, destDir string, baseRef string) error {
	// Stage all changes so we can diff against the base commit.
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:    "git",
		Args:       []string{"add", "-A"},
		WorkingDir: workspaceDir,
	})
	if err != nil {
		return fmt.Errorf("git add -A: %w", err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("git add -A failed (exit %d): %s", resp.ExitCode, resp.Stderr)
	}

	// --raw carries the post-image mode and blob hash next to each path. That
	// is what lets us restore the executable bit and recreate symlinks as
	// links; a name-only listing would flatten everything to a 0644 file.
	// --no-abbrev gives the full object ID, which the content is checked
	// against.
	resp, err = runner.Exec(ctx, &v1.ExecRequest{
		Command:    "git",
		Args:       []string{"diff", "--cached", "--raw", "--no-abbrev", "-z", BaseRef(baseRef)},
		WorkingDir: workspaceDir,
	})
	if err != nil {
		return fmt.Errorf("git diff --raw: %w", err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("git diff --raw failed (exit %d): %s", resp.ExitCode, resp.Stderr)
	}

	changed, deleted, err := parseRawDiff(resp.Stdout)
	if err != nil {
		return err
	}

	slog.Info("extracting changes from VM",
		"changed", len(changed),
		"deleted", len(deleted),
	)

	var blobs []string
	seen := make(map[string]bool)
	for _, c := range changed {
		if c.mode == gitModeSubmodule || seen[c.blob] {
			continue
		}
		seen[c.blob] = true
		blobs = append(blobs, c.blob)
	}
	staged, err := stageBlobs(ctx, runner, workspaceDir, blobs)
	if err != nil {
		return err
	}
	defer staged.remove(ctx, runner)

	// Deletions run first: a path can swap kind between the two revisions (a
	// file replaced by a directory, a symlink replaced by a real directory),
	// and clearing the old entry keeps the writes below from colliding with it.
	for _, f := range deleted {
		destPath, err := resolveDest(destDir, f)
		if err != nil {
			return err
		}
		if err := os.Remove(destPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove deleted file %s: %w", f, err)
		}
	}

	for _, c := range changed {
		if err := extractEntry(ctx, runner, staged, destDir, c); err != nil {
			return err
		}
	}

	return nil
}

// extractEntry materializes one changed entry in destDir with the kind and
// mode git recorded for it in the VM.
func extractEntry(ctx context.Context, runner RunnerProxy, staged *stagedBlobs, destDir string, c changedEntry) error {
	if c.mode == gitModeSubmodule {
		// A submodule is a commit pointer, not content we can stream out.
		slog.Warn("skipping submodule while extracting changes", "path", c.path)
		return nil
	}

	destPath, err := resolveDest(destDir, c.path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("create dir for %s: %w", c.path, err)
	}
	// Replace rather than overwrite: the entry may have changed kind, and
	// writing into an existing symlink would follow it out of destDir.
	if err := os.Remove(destPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("replace %s: %w", c.path, err)
	}

	if c.mode == gitModeSymlink {
		// A symlink is stored as a blob that holds its target. The target
		// travels as bytes, so a target that is not valid UTF-8 stays as it
		// is.
		var target bytes.Buffer
		if err := staged.read(ctx, runner, c.blob, &target); err != nil {
			return fmt.Errorf("read symlink target for %s: %w", c.path, err)
		}
		if target.Len() == 0 {
			return fmt.Errorf("read symlink target for %s: blob %s is empty", c.path, c.blob)
		}
		if err := os.Symlink(target.String(), destPath); err != nil {
			return fmt.Errorf("create symlink %s: %w", c.path, err)
		}
		return nil
	}

	var perm os.FileMode
	switch c.mode {
	case gitModeRegular:
		perm = 0o644
	case gitModeExecutable:
		perm = 0o755
	default:
		return fmt.Errorf("unsupported git mode %s for %s", c.mode, c.path)
	}

	out, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("create file %s: %w", c.path, err)
	}
	if err := staged.read(ctx, runner, c.blob, out); err != nil {
		out.Close()
		return fmt.Errorf("stream file %s from VM: %w", c.path, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close file %s: %w", c.path, err)
	}
	// The create above is subject to the process umask, so set the mode git
	// recorded explicitly.
	if err := os.Chmod(destPath, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", c.path, err)
	}

	return nil
}

// stageBlobBatch is the most blobs that one guest command writes, so that the
// arguments of the command stay far below the kernel's limit.
const stageBlobBatch = 500

// stageDirScript makes the directory that the blobs are written to, as the
// agent's user, and prints its path with no symlinks in it: the runner
// refuses to stream a path that goes through a symlink.
const stageDirScript = `set -e
d=$(mktemp -d "${TMPDIR:-/var/tmp}/kvarn-extract.XXXXXX")
cd "$d"
printf 'kvarn-extract %s\n' "$(pwd -P)"`

// stageBlobsScript writes each blob that the arguments name to a file of the
// same name in the directory $1, as the agent's user, and prints the size of
// each blob. Replace refs are ignored, so the content is the object that the
// diff named.
const stageBlobsScript = `set -e
d=$1
shift
for b in "$@"; do
	git --no-replace-objects cat-file blob "$b" > "$d/$b"
done
printf '%s\n' "$@" | git --no-replace-objects cat-file --batch-check='kvarn-blob %(objectname) %(objectsize)'`

// stagedBlobs is a directory in the guest that holds a copy of each blob that
// ExtractChanges needs, in a file named after the blob.
//
// The runner streams a file as root, and the agent's user can change its own
// files at any time, also during the extraction. The worktree path of an
// entry is therefore never streamed. git, run as the agent's user, writes the
// content of each blob to a file, so it can read only what that user can
// read. The runner then streams that file, and it refuses a symlink in the
// path, a hard link and a file that is not a regular file. The host accepts
// the bytes only when they have the size of the blob and hash to its object
// ID, so a file that the agent changes or makes longer during the transfer
// fails the extraction instead of putting other content in the diff.
//
// The files are in a directory of the agent's user and not in a directory
// that only root can reach: the checks above do not depend on who can write
// the directory, and a directory of the user's own is also removed as that
// user.
type stagedBlobs struct {
	dir   string
	sizes map[string]int64
}

// stageBlobs writes the blobs to a new directory in the guest. With no blobs
// it makes no directory.
func stageBlobs(ctx context.Context, runner RunnerProxy, workspaceDir string, blobs []string) (*stagedBlobs, error) {
	staged := &stagedBlobs{sizes: make(map[string]int64, len(blobs))}
	if len(blobs) == 0 {
		return staged, nil
	}
	for _, b := range blobs {
		if !isObjectID(b) {
			return nil, fmt.Errorf("extract changes: %q is not an object id", b)
		}
	}

	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:    "sh",
		Args:       []string{"-c", stageDirScript},
		WorkingDir: workspaceDir,
	})
	if err != nil {
		return nil, fmt.Errorf("make a directory for the changed files: %w", err)
	}
	if resp.ExitCode != 0 {
		return nil, fmt.Errorf("make a directory for the changed files failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	dir, ok := stagedDir(resp.Stdout)
	if !ok {
		return nil, fmt.Errorf("make a directory for the changed files: unexpected output %q", strings.TrimSpace(resp.Stdout))
	}
	staged.dir = dir

	for start := 0; start < len(blobs); start += stageBlobBatch {
		batch := blobs[start:min(start+stageBlobBatch, len(blobs))]
		resp, err := runner.Exec(ctx, &v1.ExecRequest{
			Command:        "sh",
			Args:           append([]string{"-c", stageBlobsScript, "sh", dir}, batch...),
			WorkingDir:     workspaceDir,
			TimeoutSeconds: gitSyncTimeout,
		})
		if err != nil {
			staged.remove(ctx, runner)
			return nil, fmt.Errorf("write the changed files: %w", err)
		}
		if resp.ExitCode != 0 {
			staged.remove(ctx, runner)
			return nil, fmt.Errorf("write the changed files failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
		}
		for _, line := range strings.Split(resp.Stdout, "\n") {
			fields := strings.Fields(line)
			if len(fields) != 3 || fields[0] != "kvarn-blob" {
				continue
			}
			size, err := strconv.ParseInt(fields[2], 10, 64)
			if err != nil || size < 0 {
				continue
			}
			staged.sizes[fields[1]] = size
		}
		for _, b := range batch {
			if _, ok := staged.sizes[b]; !ok {
				staged.remove(ctx, runner)
				return nil, fmt.Errorf("write the changed files: no size for blob %s", b)
			}
		}
	}
	return staged, nil
}

// stagedDir finds the directory that stageDirScript printed. A login shell
// can print before the script does, so the line is found by its marker. The
// path can contain spaces, so it is the rest of the line.
func stagedDir(output string) (string, bool) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		dir, ok := strings.CutPrefix(lines[i], "kvarn-extract ")
		if !ok {
			continue
		}
		ok = filepath.IsAbs(dir) && filepath.Clean(dir) == dir &&
			strings.HasPrefix(filepath.Base(dir), "kvarn-extract.")
		return dir, ok
	}
	return "", false
}

// read streams the staged copy of blob to w. It fails when the bytes do not
// have the size of the blob or do not hash to its object ID.
func (s *stagedBlobs) read(ctx context.Context, runner RunnerProxy, blob string, w io.Writer) error {
	size, ok := s.sizes[blob]
	if !ok {
		return fmt.Errorf("blob %s was not staged", blob)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	v, err := newBlobVerifier(w, blob, size, cancel)
	if err != nil {
		return err
	}
	err = runner.StreamFromGuest(streamCtx, s.dir+"/"+blob, v)
	if v.over {
		return fmt.Errorf("blob %s: the file grew past the %d bytes of the blob during the transfer", blob, size)
	}
	if err != nil {
		return err
	}
	return v.check()
}

// remove deletes the directory as the agent's user, who owns it. It runs also
// when ctx is cancelled. A failure is not reported: the directory is outside
// the worktree, so nothing that the host reads changes.
func (s *stagedBlobs) remove(ctx context.Context, runner RunnerProxy) {
	if s.dir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitCleanupTimeout)
	defer cancel()
	_, _ = runner.Exec(ctx, &v1.ExecRequest{
		Command:        "rm",
		Args:           []string{"-rf", "--", s.dir},
		WorkingDir:     "/",
		TimeoutSeconds: uint32(gitCleanupTimeout / time.Second),
	})
	s.dir = ""
}

// blobVerifier passes the content of one blob to w and checks it against the
// object ID: a git object ID is the hash of "blob <size>\x00" followed by the
// content, SHA-1 for a 40-digit ID and SHA-256 for a 64-digit one.
type blobVerifier struct {
	w    io.Writer
	id   string
	h    hash.Hash
	left int64
	stop func()
	over bool
}

func newBlobVerifier(w io.Writer, id string, size int64, stop func()) (*blobVerifier, error) {
	var h hash.Hash
	switch len(id) {
	case 40:
		h = sha1.New()
	case 64:
		h = sha256.New()
	default:
		return nil, fmt.Errorf("%q is not an object id", id)
	}
	fmt.Fprintf(h, "blob %d\x00", size)
	return &blobVerifier{w: w, id: id, h: h, left: size, stop: stop}, nil
}

func (v *blobVerifier) Write(p []byte) (int, error) {
	if int64(len(p)) > v.left {
		// Stopping the transfer is the only way to stop the guest from
		// sending more.
		v.over = true
		v.stop()
		return 0, fmt.Errorf("blob %s is longer than its size", v.id)
	}
	v.h.Write(p)
	n, err := v.w.Write(p)
	v.left -= int64(n)
	return n, err
}

// check reports whether all of the blob came and hashed to its ID.
func (v *blobVerifier) check() error {
	if v.left != 0 {
		return fmt.Errorf("blob %s: %d bytes are missing", v.id, v.left)
	}
	if sum := hex.EncodeToString(v.h.Sum(nil)); sum != v.id {
		return fmt.Errorf("blob %s: the content hashes to %s", v.id, sum)
	}
	return nil
}

// parseRawDiff parses `git diff --raw -z` output into the entries to write and
// the paths to remove. Each record is
//
//	:<srcmode> <dstmode> <srcsha> <dstsha> <status>\0<path>\0
//
// with a second path for renames and copies. The -z form is what makes this
// safe for paths containing spaces, quotes or newlines, which git would
// otherwise escape.
func parseRawDiff(output string) (changed []changedEntry, deleted []string, err error) {
	fields := strings.Split(output, "\x00")
	for i := 0; i < len(fields); {
		meta := fields[i]
		if meta == "" {
			// Trailing NUL terminator of the last record.
			i++
			continue
		}
		if !strings.HasPrefix(meta, ":") {
			return nil, nil, fmt.Errorf("unexpected git diff --raw record %q", meta)
		}
		parts := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(parts) != 5 {
			return nil, nil, fmt.Errorf("malformed git diff --raw record %q", meta)
		}
		dstMode, dstBlob, status := parts[1], parts[3], parts[4]

		// Renames and copies name both the source and the destination.
		numPaths := 1
		if status[0] == 'R' || status[0] == 'C' {
			numPaths = 2
		}
		if i+numPaths >= len(fields) {
			return nil, nil, fmt.Errorf("truncated git diff --raw record %q", meta)
		}
		paths := fields[i+1 : i+1+numPaths]
		i += 1 + numPaths

		switch status[0] {
		case 'D':
			deleted = append(deleted, paths[0])
		case 'R':
			// A rename is a write at the new path plus a removal at the old
			// one; nothing else reports the old path as gone.
			deleted = append(deleted, paths[0])
			changed = append(changed, changedEntry{path: paths[1], mode: dstMode, blob: dstBlob})
		case 'C':
			changed = append(changed, changedEntry{path: paths[1], mode: dstMode, blob: dstBlob})
		case 'A', 'M', 'T':
			changed = append(changed, changedEntry{path: paths[0], mode: dstMode, blob: dstBlob})
		default:
			return nil, nil, fmt.Errorf("unsupported git diff status %q for %q", status, paths[0])
		}
	}
	return changed, deleted, nil
}

// resolveDest maps a repository-relative path onto destDir, refusing anything
// that would land outside it. Repository contents come from the VM the agent
// controls, so a crafted path or a symlinked directory component must not turn
// an extraction into a write anywhere on the host.
func resolveDest(destDir string, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the destination directory", rel)
	}

	// Walk the parent components. destDir itself is the root of the check, so
	// reaching it through a symlink (/tmp on macOS, for instance) is fine;
	// anything below it must be a real directory.
	current := destDir
	for _, part := range strings.Split(filepath.Dir(clean), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			// The remaining components cannot exist either, and MkdirAll
			// creates real directories for them.
			break
		}
		if err != nil {
			return "", fmt.Errorf("inspect %s: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("path %q crosses symlink %s", rel, part)
		}
	}

	return filepath.Join(destDir, clean), nil
}

func parseFileList(output string) []string {
	files := []string{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, line)
		}
	}
	return files
}
