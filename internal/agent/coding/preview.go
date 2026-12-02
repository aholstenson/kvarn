package coding

import (
	"context"
	"fmt"
	"strings"

	llms "github.com/aholstenson/llms-go"

	"github.com/aholstenson/kvarn/internal/agent"
)

// Bounds of the preview tool's logs action. The default is enough to see why
// a server stopped; the cap keeps one call from filling the context.
const (
	previewLogsDefaultLines = 100
	previewLogsMaxLines     = 1000
)

// PreviewInstructions is the part of the system prompt that tells the agent
// of an interactive session about the preview kvarn serves from its VM.
func PreviewInstructions(sites []agent.PreviewSite) string {
	var b strings.Builder
	b.WriteString(`

## Preview

kvarn serves a preview of the app from this workspace. The serve steps of the repository's kvarn.yml run in the worktree you edit, so the preview shows your changes as the app's own reload picks them up. The user opens it at these addresses:
`)
	for _, site := range sites {
		fmt.Fprintf(&b, "\n- %s: %s (guest port %d)", site.Name, site.URL, site.Port)
	}
	b.WriteString(`

- Do not start a server of your own on these ports. kvarn's serve steps hold them, and a second server fails or takes the preview away from the user.
- To check the app, use curl on the guest port, for example curl -s http://localhost:PORT/. The public address does not route from inside the VM.
- Use the preview tool to see whether the serve steps run (status), to read what they printed (logs), and to start them again after a change that made a server stop or that its reload does not pick up (restart).`)
	return b.String()
}

// PreviewInput is the input of the preview tool.
type PreviewInput struct {
	Action string `json:"action" jsonschema:"enum=status,enum=logs,enum=restart,description=status shows the state of the preview and its addresses and serve processes. logs shows the last lines the serve and setup steps printed. restart stops the serve processes and starts them again and then runs the ready checks."`
	Lines  int    `json:"lines,omitempty" jsonschema:"description=For logs: how many of the last lines to return. The default is 100 and the maximum is 1000."`
}

// PreviewOutput is the result of the preview tool.
type PreviewOutput struct {
	Text string
}

// previewTool reads and restarts the preview of an interactive session. Only
// the parent loop gets it: the preview is one per session, and a sub-agent
// that restarted it would do so behind the parent's back.
type previewTool struct {
	control agent.PreviewControl
}

func (t *previewTool) Name() string { return "preview" }
func (t *previewTool) Description() string {
	return "Check or restart the preview kvarn serves from this workspace. " +
		"status shows the state, the addresses and each serve process; logs shows what the serve and setup steps printed; " +
		"restart stops the serve processes, starts them again and runs the ready checks."
}
func (t *previewTool) Schema() *PreviewInput { return &PreviewInput{} }

func (t *previewTool) Execute(ctx context.Context, input *PreviewInput) (*PreviewOutput, error) {
	switch strings.TrimSpace(input.Action) {
	case "status":
		st, err := t.control.Status(ctx)
		if err != nil {
			return nil, err
		}
		return &PreviewOutput{Text: renderPreviewStatus(st)}, nil
	case "logs":
		lines := input.Lines
		if lines <= 0 {
			lines = previewLogsDefaultLines
		}
		lines = min(lines, previewLogsMaxLines)
		logs, err := t.control.Logs(ctx, lines)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(logs) == "" {
			return &PreviewOutput{Text: "The preview has printed nothing yet."}, nil
		}
		return &PreviewOutput{Text: logs}, nil
	case "restart":
		st, err := t.control.Restart(ctx)
		if err != nil {
			return nil, err
		}
		head := "The preview restarted and its ready checks passed."
		if st.State != "ready" {
			head = "The preview did not come back."
		}
		return &PreviewOutput{Text: head + "\n\n" + renderPreviewStatus(st)}, nil
	default:
		return nil, fmt.Errorf("unknown action %q: use status, logs or restart", input.Action)
	}
}

func (t *previewTool) Render(o *PreviewOutput) llms.ToolResult {
	return llms.TextToolResult(o.Text)
}

// renderPreviewStatus writes a status as lines the model reads easily.
func renderPreviewStatus(st agent.PreviewStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "State: %s", st.State)
	if st.Error != "" {
		fmt.Fprintf(&b, "\nError: %s", st.Error)
	}
	if len(st.Sites) > 0 {
		b.WriteString("\nSites:")
		for _, site := range st.Sites {
			fmt.Fprintf(&b, "\n- %s: %s (guest port %d)", site.Name, site.URL, site.Port)
		}
	}
	if len(st.Processes) > 0 {
		b.WriteString("\nServe processes:")
		for _, p := range st.Processes {
			if p.Running {
				fmt.Fprintf(&b, "\n- %s: running", p.Name)
			} else {
				fmt.Fprintf(&b, "\n- %s: exited with code %d", p.Name, p.ExitCode)
			}
		}
	} else {
		b.WriteString("\nServe processes: none reported")
	}
	return b.String()
}
