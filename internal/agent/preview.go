package agent

import "context"

// ChatPreview describes the preview an interactive session serves from its
// own VM: kvarn runs the repository's serve steps in the worktree the agent
// edits, and routes the site URLs to them. The agent gets the facts here in
// its instructions and the control as its preview tool. Only an interactive
// session has one.
type ChatPreview struct {
	// Sites are the addresses the preview answers on, with the guest port
	// behind each.
	Sites []PreviewSite
	// Control is how the agent reads and restarts the preview. It runs on
	// the host, outside the turn's model loop, so its calls are safe while
	// the turn runs.
	Control PreviewControl
}

// PreviewSite is one address of a chat preview.
type PreviewSite struct {
	Name string
	// URL is the address a person opens.
	URL string
	// Port is the guest port the site's server listens on.
	Port uint16
}

// PreviewControl reads and restarts the preview of an interactive session.
type PreviewControl interface {
	// Status returns where the preview is now.
	Status(ctx context.Context) (PreviewStatus, error)
	// Logs returns the last lines of what the serve and setup steps printed,
	// at most lines of them.
	Logs(ctx context.Context, lines int) (string, error)
	// Restart stops the serve steps, starts them again and runs the ready
	// checks. It returns the status after the checks. A failed restart is in
	// the status, not in the error: the error is for a restart that could not
	// be tried at all.
	Restart(ctx context.Context) (PreviewStatus, error)
}

// PreviewStatus is where a chat preview is.
type PreviewStatus struct {
	// State is "starting", "ready", "failed" or "stopped".
	State string
	// Error is why the last bring-up or restart failed.
	Error string
	Sites []PreviewSite
	// Processes are the serve steps as the guest reports them. Empty when
	// the guest cannot be asked.
	Processes []PreviewProcess
}

// PreviewProcess is one serve step of a chat preview.
type PreviewProcess struct {
	Name    string
	Running bool
	// ExitCode is how the process ended. It has a meaning only when Running
	// is false.
	ExitCode int32
}
