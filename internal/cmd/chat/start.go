package chat

import (
	"context"
	"fmt"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/cmd/client"
)

// StartCmd starts an interactive session and opens its chat.
type StartCmd struct {
	connectFlags

	Project string   `arg:"" help:"Project name."`
	Prompt  string   `arg:"" optional:"" help:"The first message to the agent. Empty = ask for it."`
	Branch  string   `help:"Branch to start from; defaults to the project's default branch. Mutually exclusive with --pr-ref." default:""`
	PRRef   string   `name:"pr-ref" help:"Continue this pull request: work on its head branch, and let a submit push a follow-up commit to it. In the forge's own format (GitHub: the PR number)." default:""`
	Mode    string   `help:"Agent mode: a built-in (see 'kvarn modes list') or one the project's kvarn.yml defines." default:""`
	Attach  []string `help:"File to send with the first message, as [DELIVERY=]PATH (repeatable). Same rules as 'kvarn jobs start --attach'." placeholder:"[DELIVERY=]PATH"`

	IdempotencyKey string            `help:"Key that makes this start replayable: resending it returns the session the first request created instead of starting a second one." default:""`
	Meta           map[string]string `help:"Annotation to record on the session, as key=value (repeatable). Never seen by the agent." placeholder:"KEY=VALUE"`
	Detach         bool              `help:"Print the session ID and return instead of opening the chat."`
}

func (c *StartCmd) Run() error {
	t, stop := osTerminal()
	defer stop()
	return c.run(context.Background(), t)
}

func (c *StartCmd) run(ctx context.Context, t terminal) error {
	prompt := c.Prompt
	if strings.TrimSpace(prompt) == "" {
		if c.Detach {
			return fmt.Errorf("a prompt is required with --detach")
		}
		fmt.Fprint(t.out, "What should the agent do? ")
		line, ok := <-t.lines
		if !ok || strings.TrimSpace(line) == "" {
			return fmt.Errorf("no prompt given")
		}
		prompt = line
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
