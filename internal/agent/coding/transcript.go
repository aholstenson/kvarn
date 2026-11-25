package coding

import (
	"fmt"
	"strings"
	"unicode/utf8"

	llms "github.com/aholstenson/llms-go"
)

// repairTranscript returns msgs with a result for every tool call. A turn
// that stopped while tools ran leaves an assistant message whose calls have
// no results, and every provider refuses such a transcript, so each missing
// result is added with reason as its error. Tool results come before any
// other part of the message, which is the order the providers require.
// Messages are not changed in place.
func repairTranscript(msgs []*llms.Message, reason string) []*llms.Message {
	out := make([]*llms.Message, 0, len(msgs)+1)
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		out = append(out, m)
		calls := toolCallParts(m)
		if len(calls) == 0 {
			continue
		}

		var next *llms.Message
		if i+1 < len(msgs) && msgs[i+1].Role == llms.RoleUser && hasToolResults(msgs[i+1]) {
			next = msgs[i+1]
			i++
		}
		answered := make(map[string]bool)
		if next != nil {
			for _, p := range next.Parts {
				if r, ok := p.(*llms.ToolResultPart); ok {
					answered[r.ID] = true
				}
			}
		}
		var missing []llms.MessagePart
		for _, call := range calls {
			if !answered[call.ID] {
				missing = append(missing, &llms.ToolResultPart{ID: call.ID, Name: call.Name, Error: reason})
			}
		}
		if len(missing) == 0 {
			out = append(out, next)
			continue
		}

		var results, others []llms.MessagePart
		cache := false
		if next != nil {
			cache = next.Cache
			for _, p := range next.Parts {
				if _, ok := p.(*llms.ToolResultPart); ok {
					results = append(results, p)
				} else {
					others = append(others, p)
				}
			}
		}
		parts := make([]llms.MessagePart, 0, len(results)+len(missing)+len(others))
		parts = append(parts, results...)
		parts = append(parts, missing...)
		parts = append(parts, others...)
		out = append(out, &llms.Message{Role: llms.RoleUser, Parts: parts, Cache: cache})
	}
	return out
}

func toolCallParts(m *llms.Message) []*llms.ToolCallPart {
	if m == nil || m.Role != llms.RoleAssistant {
		return nil
	}
	var calls []*llms.ToolCallPart
	for _, p := range m.Parts {
		if c, ok := p.(*llms.ToolCallPart); ok {
			calls = append(calls, c)
		}
	}
	return calls
}

func hasToolResults(m *llms.Message) bool {
	for _, p := range m.Parts {
		if _, ok := p.(*llms.ToolResultPart); ok {
			return true
		}
	}
	return false
}

// defaultSummaryBudget is the transcript size, in bytes, above which the
// summary works on a condensed copy when the model's context window is not
// known. It is about 100k tokens.
const defaultSummaryBudget = 400_000

// summaryToolResultCap is how much of each tool result a condensed copy
// keeps. The agent's own words and tool calls say what changed; the bulk of a
// long transcript is command output that the summary does not need.
const summaryToolResultCap = 1024

// summaryTranscript returns the transcript the summary and the pull request
// revision are written from. A transcript that fits stays as it is, so the
// call reuses the cached prefix of the conversation. One that is too large
// for the model, as a long interactive conversation becomes, is condensed: the
// summary then still gets written instead of failing on the context window.
func (c *codingConversation) summaryTranscript() []*llms.Message {
	msgs := c.transcript()
	budget := summaryBudget(c.models.Classes[ModelMain])
	if transcriptSize(msgs) <= budget {
		return msgs
	}
	return condenseTranscript(msgs, budget, c.requestsForSummary())
}

// requestsForSummary returns the user's messages of an interactive
// conversation, which a condensed copy restates when it must leave early
// messages out.
func (c *codingConversation) requestsForSummary() []string {
	if c.interactive == nil {
		return nil
	}
	c.interactive.mu.Lock()
	defer c.interactive.mu.Unlock()
	return append([]string(nil), c.interactive.requests...)
}

// summaryBudget is the transcript size in bytes the summary call may send:
// half the model's input window at about four bytes a token, which leaves
// room for the system prompt, the request and the answer.
func summaryBudget(model llms.Model) int {
	if model == nil {
		return defaultSummaryBudget
	}
	info, ok := llms.ModelInfoOf(model)
	if !ok {
		return defaultSummaryBudget
	}
	tokens := info.Limits.Input
	if tokens == 0 {
		tokens = info.Limits.Context
	}
	if tokens <= 0 {
		return defaultSummaryBudget
	}
	return tokens * 4 / 2
}

// transcriptSize estimates the size of msgs in bytes.
func transcriptSize(msgs []*llms.Message) int {
	n := 0
	for _, m := range msgs {
		n += messageSize(m)
	}
	return n
}

func messageSize(m *llms.Message) int {
	n := 0
	for _, p := range m.Parts {
		n += partSize(p)
	}
	return n
}

func partSize(p llms.MessagePart) int {
	switch p := p.(type) {
	case *llms.TextPart:
		return len(p.Text)
	case *llms.BinaryPart:
		return len(p.Data)
	case *llms.ImagePart:
		return len(p.URL)
	case *llms.ToolCallPart:
		return len(p.Name) + len(p.Arguments)
	case *llms.ToolResultPart:
		n := len(p.Text) + len(p.Error)
		for _, a := range p.Attachments {
			n += partSize(a)
		}
		return n
	case *llms.ThinkingPart:
		return len(p.Text) + len(p.Data)
	}
	return 0
}

// condenseTranscript makes a smaller copy of msgs for the summary. It cuts
// each tool result down, replaces files and images with a line that names
// them, and drops reasoning. When the copy is still over budget, it keeps the
// first message and the most recent ones, and puts a note with the user's
// requests in place of the messages it leaves out.
func condenseTranscript(msgs []*llms.Message, budget int, requests []string) []*llms.Message {
	condensed := make([]*llms.Message, 0, len(msgs))
	for _, m := range msgs {
		if cm := condenseMessage(m); cm != nil {
			condensed = append(condensed, cm)
		}
	}
	if transcriptSize(condensed) <= budget || len(condensed) < 3 {
		return condensed
	}

	// Leave out a run of messages after the first. The kept tail starts at a
	// user message that carries no tool results, so no result is separated
	// from its call.
	note := omittedNote(requests)
	head := condensed[0]
	size := messageSize(head) + messageSize(note)
	start := len(condensed)
	tail := 0
	for i := len(condensed) - 1; i >= 1; i-- {
		tail += messageSize(condensed[i])
		if size+tail > budget {
			break
		}
		if condensed[i].Role == llms.RoleUser && !hasToolResults(condensed[i]) {
			start = i
		}
	}
	if start >= len(condensed) {
		// Not even the last request fits. Keep it anyway: the call may still
		// fit once the model counts tokens rather than bytes, and the
		// fallback title is what follows if it does not.
		for i := len(condensed) - 1; i >= 1; i-- {
			if condensed[i].Role == llms.RoleUser && !hasToolResults(condensed[i]) {
				start = i
				break
			}
		}
	}
	if start >= len(condensed) || start <= 1 {
		return condensed
	}
	out := make([]*llms.Message, 0, len(condensed)-start+2)
	out = append(out, head, note)
	return append(out, condensed[start:]...)
}

func omittedNote(requests []string) *llms.Message {
	var sb strings.Builder
	sb.WriteString("[Earlier messages of this conversation were left out of this copy to fit the model's context.")
	if len(requests) > 0 {
		sb.WriteString(" The user's messages, in order:")
		for i, r := range requests {
			r = strings.TrimSpace(r)
			if len(r) > 2000 {
				r = cutUTF8(r, 2000) + " …"
			}
			fmt.Fprintf(&sb, "\n%d. %s", i+1, r)
		}
	}
	sb.WriteString("]")
	return llms.NewMessage(llms.RoleUser, llms.NewTextPart(sb.String()))
}

// condenseMessage returns the condensed form of m, or nil when nothing of it
// is left.
func condenseMessage(m *llms.Message) *llms.Message {
	parts := make([]llms.MessagePart, 0, len(m.Parts))
	for _, p := range m.Parts {
		switch p := p.(type) {
		case *llms.ThinkingPart:
			// Reasoning explains how a step was chosen, not what changed.
		case *llms.BinaryPart:
			parts = append(parts, llms.NewTextPart(fmt.Sprintf("[file %q (%s) left out of this copy]", p.Name, p.MediaType)))
		case *llms.ImagePart:
			parts = append(parts, llms.NewTextPart("[image left out of this copy]"))
		case *llms.ToolResultPart:
			r := &llms.ToolResultPart{ID: p.ID, Name: p.Name, Text: p.Text, Error: p.Error}
			if len(r.Text) > summaryToolResultCap {
				kept := cutUTF8(r.Text, summaryToolResultCap)
				r.Text = fmt.Sprintf("%s\n[%d more bytes left out of this copy]", kept, len(r.Text)-len(kept))
			}
			if len(p.Attachments) > 0 {
				r.Text += fmt.Sprintf("\n[%d attachment(s) left out of this copy]", len(p.Attachments))
			}
			parts = append(parts, r)
		default:
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return &llms.Message{Role: m.Role, Parts: parts}
}

// cutUTF8 returns at most n bytes of s, cut at a rune boundary so the result
// stays valid UTF-8.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
