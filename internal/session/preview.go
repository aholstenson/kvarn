package session

import (
	"encoding/json"
	"errors"
)

// PreviewChoice is whether an interactive session serves a preview of its
// work from its own VM.
//
// On a request it has three values: PreviewDefault follows the repository's
// `preview.interactive.enabled`, PreviewOn and PreviewOff override it. As a
// decision PreviewDefault means "not decided yet", which is the case only
// until the session's first VM boots.
type PreviewChoice string

const (
	PreviewDefault PreviewChoice = ""
	PreviewOn      PreviewChoice = "on"
	PreviewOff     PreviewChoice = "off"
)

// ErrPreviewDecided is returned by Store.DecidePreview when the session
// already has a decision. A decision is fixed for the session's life: a resume
// must never widen the VM's egress because the agent changed kvarn.yml.
var ErrPreviewDecided = errors.New("the session's preview decision is already made")

const kindPreview = "preview"

// PreviewEventState is where the preview of an interactive session is.
type PreviewEventState string

const (
	// PreviewStarting is the bring-up in progress: the preview setup, the
	// serve steps and the ready checks.
	PreviewStarting PreviewEventState = "starting"
	// PreviewReady is the preview serving at its URLs.
	PreviewReady PreviewEventState = "ready"
	// PreviewFailed is a bring-up that did not finish. The session goes on.
	PreviewFailed PreviewEventState = "failed"
	// PreviewStopped is a preview that does not serve now, because the
	// session has no VM or has ended.
	PreviewStopped PreviewEventState = "stopped"
)

// PreviewSite is one address the preview of an interactive session answers
// on.
type PreviewSite struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// PreviewEvent reports a change of the preview an interactive session
// serves. It is durable, so a client that connects later still finds the
// URLs.
type PreviewEvent struct {
	SessionID string
	State     PreviewEventState
	// Sites are the addresses of the preview, sorted by name. They are the
	// same for the session's whole life.
	Sites []PreviewSite
	// Error is why the bring-up failed, when State is PreviewFailed.
	Error string
}

func (PreviewEvent) isSessionEvent() {}

type previewPayload struct {
	SessionID string        `json:"session_id"`
	State     string        `json:"state"`
	Sites     []PreviewSite `json:"sites,omitempty"`
	Error     string        `json:"error,omitempty"`
}

func encodePreview(ev PreviewEvent) ([]byte, error) {
	return json.Marshal(previewPayload{
		SessionID: ev.SessionID,
		State:     string(ev.State),
		Sites:     ev.Sites,
		Error:     ev.Error,
	})
}

func decodePreview(payload []byte) (Event, error) {
	var p previewPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, err
	}
	return PreviewEvent{
		SessionID: p.SessionID,
		State:     PreviewEventState(p.State),
		Sites:     p.Sites,
		Error:     p.Error,
	}, nil
}
