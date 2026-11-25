package coding

import (
	"context"
	"fmt"
	"strings"
	"sync"

	llms "github.com/aholstenson/llms-go"

	"github.com/aholstenson/kvarn/internal/agent"
)

// maxQuestionChoices bounds the suggested answers of one question. A longer
// list is no longer a choice the user can scan.
const maxQuestionChoices = 8

// askState holds the question the agent asked in the current step. The tool
// only records the question: the turn loop ends the turn after the step, so
// nothing waits for the user inside a tool call and the step budget, the tool
// timeout and the VM are not held while the user thinks.
type askState struct {
	mu       sync.Mutex
	question *agent.Question
}

// set records q. A second question in the same step is refused, because the
// user can answer only one at a time and the first one would get lost.
func (s *askState) set(q agent.Question) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.question != nil {
		return fmt.Errorf("a question is already waiting for the user in this step; ask one question at a time")
	}
	s.question = &q
	return nil
}

// take returns the recorded question and clears it.
func (s *askState) take() *agent.Question {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.question
	s.question = nil
	return q
}

// AskUserInput is the input of ask_user.
type AskUserInput struct {
	Question string   `json:"question" jsonschema:"description=One clear question for the user. Say what you need to know and why it matters for the work."`
	Choices  []string `json:"choices,omitempty" jsonschema:"description=Optional suggested answers when there is a small set of good ones. The user can still answer freely."`
}

// AskUserOutput is the result of ask_user.
type AskUserOutput struct {
	Message string
}

type askUserTool struct {
	state *askState
}

func (t *askUserTool) Name() string { return "ask_user" }
func (t *askUserTool) Description() string {
	return "Ask the user a question and end your turn. Use it when the request is unclear in a way the repository cannot answer, or when a decision belongs to the user. " +
		"Your turn ends after this step, and the answer arrives as the next user message. Call it alone, as the last thing you do in a turn."
}
func (t *askUserTool) Schema() *AskUserInput { return &AskUserInput{} }

func (t *askUserTool) Execute(_ context.Context, input *AskUserInput) (*AskUserOutput, error) {
	question := strings.TrimSpace(input.Question)
	if question == "" {
		return nil, fmt.Errorf("question cannot be empty")
	}
	var choices []string
	for _, c := range input.Choices {
		if c = strings.TrimSpace(c); c != "" {
			choices = append(choices, c)
		}
	}
	if len(choices) > maxQuestionChoices {
		return nil, fmt.Errorf("give at most %d choices; %d is too many for the user to compare", maxQuestionChoices, len(choices))
	}
	if err := t.state.set(agent.Question{Text: question, Choices: choices}); err != nil {
		return nil, err
	}
	return &AskUserOutput{Message: "The question was shown to the user. Your turn ends now; the answer arrives as the next user message."}, nil
}

func (t *askUserTool) Render(o *AskUserOutput) llms.ToolResult {
	return llms.TextToolResult(o.Message)
}
