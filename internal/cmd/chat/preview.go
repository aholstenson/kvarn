package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
)

// PreviewCmd is the parent of the commands that read and restart the preview
// an interactive session serves from its own VM.
type PreviewCmd struct {
	Status  PreviewStatusCmd  `cmd:"" help:"Show where the preview of an interactive session is: its state, URLs and serve steps."`
	Restart PreviewRestartCmd `cmd:"" help:"Stop the serve steps of a live session's preview, start them again and wait for the ready checks."`
}

// PreviewStatusCmd prints where the session's preview is.
type PreviewStatusCmd struct {
	connectFlags
	sessionArg

	JSON bool `help:"Emit JSON instead of text." name:"json"`
}

func (c *PreviewStatusCmd) Run() error {
	return c.run(context.Background(), os.Stdout)
}

func (c *PreviewStatusCmd) run(ctx context.Context, out io.Writer) error {
	resp, err := c.client().GetSessionPreview(ctx, &v1.GetSessionPreviewRequest{SessionId: c.SessionID})
	if err != nil {
		return fmt.Errorf("get preview: %w", err)
	}
	if c.JSON {
		return printJSON(out, resp)
	}
	printPreviewStatus(out, resp.Preview)
	return nil
}

// PreviewRestartCmd restarts the serve steps of the session's preview. It
// waits for the ready checks, so a script can use its exit status.
type PreviewRestartCmd struct {
	connectFlags
	sessionArg

	JSON bool `help:"Emit JSON instead of text." name:"json"`
}

func (c *PreviewRestartCmd) Run() error {
	return c.run(context.Background(), os.Stdout, os.Stderr)
}

func (c *PreviewRestartCmd) run(ctx context.Context, out, errOut io.Writer) error {
	if !c.JSON {
		fmt.Fprintln(errOut, "Restarting the preview; this waits for its ready checks.")
	}
	resp, err := c.client().RestartSessionPreview(ctx, &v1.RestartSessionPreviewRequest{SessionId: c.SessionID})
	if err != nil {
		return fmt.Errorf("restart preview: %w", err)
	}
	if c.JSON {
		if err := printJSON(out, resp); err != nil {
			return err
		}
	} else {
		printPreviewStatus(out, resp.Preview)
	}
	if resp.Preview.GetState() == v1.SessionPreviewState_SESSION_PREVIEW_STATE_FAILED {
		return errors.New("the preview did not start again")
	}
	return nil
}

// printPreviewStatus writes a preview's state, its URLs and its serve steps.
func printPreviewStatus(out io.Writer, st *v1.SessionPreviewStatus) {
	fmt.Fprintf(out, "Preview: %s\n", previewStateName(st.GetState()))
	if st.GetError() != "" {
		fmt.Fprintf(out, "Error: %s\n", st.GetError())
	}
	if len(st.GetSites()) > 0 {
		fmt.Fprintln(out, "URLs:")
		width := 0
		for _, site := range st.GetSites() {
			width = max(width, len(site.Name))
		}
		for _, site := range st.GetSites() {
			fmt.Fprintf(out, "  %-*s  %s\n", width, site.Name, site.Url)
		}
	}
	if len(st.GetProcesses()) > 0 {
		fmt.Fprintln(out, "Serve steps:")
		width := 0
		for _, proc := range st.GetProcesses() {
			width = max(width, len(proc.Name))
		}
		for _, proc := range st.GetProcesses() {
			state := "running"
			if !proc.Running {
				state = fmt.Sprintf("exited with code %d", proc.ExitCode)
			}
			fmt.Fprintf(out, "  %-*s  %s\n", width, proc.Name, state)
		}
	}
}

// previewStateName is the word for a preview state, as the chat's events
// print it.
func previewStateName(s v1.SessionPreviewState) string {
	name := strings.TrimPrefix(s.String(), "SESSION_PREVIEW_STATE_")
	if s == v1.SessionPreviewState_SESSION_PREVIEW_STATE_UNSPECIFIED {
		name = "unknown"
	}
	return strings.ToLower(name)
}
