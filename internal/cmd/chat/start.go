package chat

import (
	"context"
	"fmt"
	"os"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/cmd/client"
)

// StartCmd starts an interactive session and opens its chat.
type StartCmd struct {
	connectFlags

	Project string   `arg:"" help:"Project name."`
	Prompt  string   `arg:"" optional:"" help:"The first message to the agent, or - to read it from stdin. Empty = ask for it."`
	File    string   `help:"Read the first message from this file, or from stdin with -." placeholder:"PATH" default:""`
	Branch  string   `help:"Branch to start from; defaults to the project's default branch. Mutually exclusive with --pr-ref." default:""`
	PRRef   string   `name:"pr-ref" help:"Continue this pull request: work on its head branch, and let a submit push a follow-up commit to it. In the forge's own format (GitHub: the PR number)." default:""`
	Mode    string   `help:"Agent mode: a built-in (see 'kvarn modes list') or one the project's kvarn.yml defines." default:""`
	Attach  []string `help:"File to send with the first message, as [DELIVERY=]PATH (repeatable). Same rules as 'kvarn jobs start --attach'." placeholder:"[DELIVERY=]PATH" sep:"none"`

	IdempotencyKey string            `help:"Key that makes this start replayable: resending it returns the session the first request created instead of starting a second one." default:""`
	Meta           map[string]string `help:"Annotation to record on the session, as key=value (repeatable). Never seen by the agent." placeholder:"KEY=VALUE"`
	Detach         bool              `help:"Print the session ID and return instead of opening the chat."`
	Preview        bool              `help:"Serve a preview of the work from the chat's VM. The agent then gets the preview.network egress of kvarn.yml. Without this flag or --no-preview, kvarn.yml's preview.interactive.enabled decides." xor:"preview"`
	NoPreview      bool              `name:"no-preview" help:"Do not serve a preview, even when kvarn.yml turns chat previews on." xor:"preview"`
}

func (c *StartCmd) Run() error {
	if c.Prompt == "-" || c.File == "-" {
		// Only the message is read from stdin, so nothing else may read
		// it first; run refuses this without --detach.
		return c.run(context.Background(), terminal{in: os.Stdin, out: os.Stdout, errOut: os.Stderr})
	}
	t, stop := osTerminal()
	defer stop()
	return c.run(context.Background(), t)
}

func (c *StartCmd) run(ctx context.Context, t terminal) error {
	if (c.Prompt == "-" || c.File == "-") && !c.Detach {
		// The chat reads its lines from stdin, so stdin cannot also hold
		// the first message.
		return fmt.Errorf("reading the first message from stdin needs --detach; without it the chat reads stdin")
	}
	prompt, err := readMessage(c.Prompt, c.File, t.in)
	if err != nil {
		return err
	}
	if strings.TrimSpace(prompt) == "" {
		switch {
		case c.Prompt != "" || c.File != "":
			return fmt.Errorf("the first message is empty")
		case c.Detach:
			return fmt.Errorf("a prompt is required with --detach")
		}
		if prompt, err = askPrompt(t); err != nil {
			return err
		}
	}

	req := &v1.StartJobRequest{
		Project:        c.Project,
		Prompt:         prompt,
		Mode:           c.Mode,
		IdempotencyKey: c.IdempotencyKey,
		Metadata:       c.Meta,
		Interactive:    true,
	}
	switch {
	case c.Preview:
		req.InteractivePreview = v1.InteractivePreview_INTERACTIVE_PREVIEW_ON
	case c.NoPreview:
		req.InteractivePreview = v1.InteractivePreview_INTERACTIVE_PREVIEW_OFF
	}
	switch {
	case c.PRRef != "" && c.Branch != "":
		return fmt.Errorf("--branch and --pr-ref are alternatives: a pull request already fixes the branch its commits land on")
	case c.PRRef != "":
		req.StartFrom = &v1.StartJobRequest_PrRef{PrRef: c.PRRef}
	case c.Branch != "":
		req.StartFrom = &v1.StartJobRequest_Branch{Branch: c.Branch}
	}
	attachments, err := client.Attachments(c.Attach)
	if err != nil {
		return err
	}
	req.Attachments = attachments

	oc := c.client()
	resp, err := oc.StartJob(ctx, req)
	if err != nil {
		return fmt.Errorf("start session: %w", err)
	}
	fmt.Fprintf(t.out, "Session: %s\n", resp.SessionId)
	if resp.Duplicate {
		fmt.Fprintf(t.out, "Idempotency key %q already started this session; no new session was started.\n", c.IdempotencyKey)
	}
	if c.Detach {
		return nil
	}
	return newView(oc, resp.SessionId, t).run(ctx)
}

// askPrompt asks for the first message. It takes the same multi-line forms
// as the chat, so a long task can be typed or pasted here too.
func askPrompt(t terminal) (string, error) {
	fmt.Fprint(t.out, "What should the agent do? ")
	var c composer
	for {
		select {
		case line, ok := <-t.lines:
			if !ok {
				if c.active() {
					return "", fmt.Errorf("no prompt given: the input ended inside an unfinished message")
				}
				return "", fmt.Errorf("no prompt given")
			}
			msg, done := c.add(line)
			if !done {
				if t.tty {
					fmt.Fprint(t.out, c.prompt())
				}
				continue
			}
			if strings.TrimSpace(msg.text) == "" {
				return "", fmt.Errorf("no prompt given")
			}
			return msg.text, nil
		case <-t.signals:
			fmt.Fprintln(t.out)
			return "", fmt.Errorf("no prompt given")
		}
	}
}
