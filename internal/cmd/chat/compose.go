package chat

import "strings"

// blockFence is the line that opens and closes a block message. Only the
// fence on a line of its own counts, so text that contains three quotes is
// never taken for one.
const blockFence = `"""`

// composeMode says how the composer collects the lines of one message.
type composeMode int

const (
	// composeIdle: no message is in progress.
	composeIdle composeMode = iota
	// composeContinued: the last line ended in a backslash, so the next line
	// continues the message.
	composeContinued
	// composeBlock: a fence line opened a block, and the lines up to the
	// next fence line are the message.
	composeBlock
)

// composer collects the lines of one message, so a message can have more than
// one line in a chat that reads its input one line at a time. The two forms
// cover the two ways text arrives: a person who types a few lines ends each
// one but the last with "\", and text that is pasted or piped goes between
// two fence lines, where nothing is changed.
type composer struct {
	mode  composeMode
	lines []string
}

// composed is a message the composer has finished.
type composed struct {
	text string
	// multi is true when the message came from more than one input line.
	// Only a single line can be the number of a suggested answer.
	multi bool
	// block is true for a fenced message, whose text is sent as it was
	// written.
	block bool
}

// active reports whether a message is in progress.
func (c *composer) active() bool {
	return c.mode != composeIdle
}

// reset discards the message in progress.
func (c *composer) reset() {
	c.mode = composeIdle
	c.lines = nil
}

// add takes one input line. It returns the message and true when the line
// finishes one.
func (c *composer) add(line string) (composed, bool) {
	switch c.mode {
	case composeBlock:
		if strings.TrimSpace(line) == blockFence {
			msg := composed{text: strings.Join(c.lines, "\n"), multi: true, block: true}
			c.reset()
			return msg, true
		}
		c.lines = append(c.lines, line)
		return composed{}, false
	case composeContinued:
		if rest, ok := strings.CutSuffix(line, `\`); ok {
			c.lines = append(c.lines, rest)
			return composed{}, false
		}
		msg := composed{text: strings.Join(append(c.lines, line), "\n"), multi: true}
		c.reset()
		return msg, true
	}

	if strings.TrimSpace(line) == blockFence {
		c.mode = composeBlock
		return composed{}, false
	}
	if rest, ok := strings.CutSuffix(line, `\`); ok {
		c.mode = composeContinued
		c.lines = []string{rest}
		return composed{}, false
	}
	return composed{text: line}, true
}

// prompt is the prompt that asks for the next line of a message in progress.
// A block shows the fence, which is also the line that finishes it.
func (c *composer) prompt() string {
	if c.mode == composeBlock {
		return `"""> `
	}
	return "...> "
}
