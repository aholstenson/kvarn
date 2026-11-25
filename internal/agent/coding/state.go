package coding

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	llms "github.com/aholstenson/llms-go"
)

// conversationStateVersion is the version of the format ExportState writes.
// A change that an older build cannot read correctly gets a new version, and
// decodeState keeps reading every older one.
const conversationStateVersion = 1

// conversationState is the persisted form of an interactive conversation:
// everything the next turn needs that the guest workspace does not hold.
//
// The transcript uses the llms-go message codec, which tags each part with
// its type, so files and images in user messages and tool results keep their
// bytes (base64 in the JSON). The models, tools and system prompt are not in
// it: a restore builds them again from the configuration and context of the
// new process.
type conversationState struct {
	Version int `json:"version"`
	// Mode is the name of the mode the conversation ran with. It is a record
	// for people who read the state; a restore uses the mode of its context.
	Mode       string          `json:"mode,omitempty"`
	Transcript []*llms.Message `json:"transcript"`
	// Requests are the texts of the user's messages, in order.
	Requests []string `json:"requests,omitempty"`
	// Notice opens the first message of the next turn. A state taken during
	// a turn carries the notice that the turn was cut short.
	Notice string `json:"notice,omitempty"`
	Turns  int    `json:"turns"`

	Tasks      []Task `json:"tasks,omitempty"`
	NextTaskID int    `json:"next_task_id,omitempty"`
	// Merge is the merge the conversation has open or has finished.
	Merge *mergeSnapshot `json:"merge,omitempty"`
	// Validator holds the findings of earlier prompt checks, keyed per
	// check, so a check after a restore can say what changed since the last
	// one.
	Validator map[string][]string `json:"validator,omitempty"`
}

type mergeSnapshot struct {
	Started   bool     `json:"started"`
	Finished  bool     `json:"finished"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// ExportState returns the conversation state. During a turn it returns the
// state after the last completed step, marked so that the next turn knows the
// turn was cut short.
func (c *codingConversation) ExportState() ([]byte, error) {
	st := c.interactive
	if st == nil {
		return nil, errors.New("not an interactive conversation")
	}

	st.mu.Lock()
	state := conversationState{
		Version:  conversationStateVersion,
		Requests: slices.Clone(st.requests),
		Notice:   st.notice,
		Turns:    st.turns,
	}
	switch {
	case st.running && st.accepting:
		state.Transcript = slices.Clone(st.boundary)
		state.Notice = restartNotice
	case st.running:
		state.Transcript = slices.Clone(st.boundary)
	default:
		// The lock keeps a turn from starting while the transcript is read.
		state.Transcript = c.transcript()
	}
	st.mu.Unlock()

	if c.mode != nil {
		state.Mode = c.mode.Name
	}
	if tk := c.toolkit; tk != nil {
		state.Tasks, state.NextTaskID = tk.tasks.snapshot()
		if tk.merge != nil {
			tk.merge.mu.Lock()
			if tk.merge.started || tk.merge.finished {
				state.Merge = &mergeSnapshot{
					Started:   tk.merge.started,
					Finished:  tk.merge.finished,
					Conflicts: slices.Clone(tk.merge.conflicts),
				}
			}
			tk.merge.mu.Unlock()
		}
	}
	state.Validator = c.validator.snapshot()

	data, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("encode conversation state: %w", err)
	}
	return data, nil
}

// decodeState reads a state written by ExportState of this or an earlier
// version.
func decodeState(data []byte) (*conversationState, error) {
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("decode conversation state: %w", err)
	}
	switch {
	case head.Version == 0:
		return nil, errors.New("decode conversation state: no version")
	case head.Version > conversationStateVersion:
		return nil, fmt.Errorf("decode conversation state: version %d is newer than this build reads (%d)",
			head.Version, conversationStateVersion)
	}
	var state conversationState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decode conversation state: %w", err)
	}
	for i, m := range state.Transcript {
		if m == nil {
			return nil, fmt.Errorf("decode conversation state: message %d is empty", i)
		}
	}
	return &state, nil
}

// applyState puts a decoded state into a conversation that open built.
func (c *codingConversation) applyState(state *conversationState) {
	// A state is valid when it is written, but repairing again costs
	// nothing and keeps a state from another writer from breaking every
	// turn that follows.
	c.sess = nil
	c.history = repairTranscript(state.Transcript, interruptedToolResult)

	st := c.interactive
	st.mu.Lock()
	st.requests = slices.Clone(state.Requests)
	st.notice = state.Notice
	st.turns = state.Turns
	st.boundary = slices.Clone(c.history)
	st.mu.Unlock()

	if tk := c.toolkit; tk != nil {
		tk.tasks.restore(state.Tasks, state.NextTaskID)
		if state.Merge != nil && tk.merge != nil {
			tk.merge.mu.Lock()
			tk.merge.started = state.Merge.Started
			tk.merge.finished = state.Merge.Finished
			tk.merge.conflicts = slices.Clone(state.Merge.Conflicts)
			tk.merge.mu.Unlock()
		}
	}
	c.validator.restore(state.Validator)
}

// snapshot returns a copy of the tasks and the next ID to hand out.
func (l *TaskList) snapshot() ([]Task, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.tasks), l.nextID
}

// restore replaces the list. The next ID never goes below one past the
// highest numeric ID in the list, so a new task cannot reuse an ID.
func (l *TaskList) restore(tasks []Task, nextID int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tasks = slices.Clone(tasks)
	if l.tasks == nil {
		l.tasks = make([]Task, 0)
	}
	for _, t := range l.tasks {
		var n int
		if _, err := fmt.Sscanf(t.ID, "%d", &n); err == nil && n >= nextID {
			nextID = n + 1
		}
	}
	if nextID < 1 {
		nextID = 1
	}
	l.nextID = nextID
}

func (s *validatorState) snapshot() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.previous) == 0 {
		return nil
	}
	out := make(map[string][]string, len(s.previous))
	for k, v := range s.previous {
		out[k] = slices.Clone(v)
	}
	return out
}

func (s *validatorState) restore(previous map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.previous = maps.Clone(previous)
}
