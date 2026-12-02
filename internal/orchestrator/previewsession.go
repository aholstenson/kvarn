package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// A chat can serve a preview of its work from its own VM. The preview manager
// keeps the record and routes to it, but it does not own the VM: the chat
// boots it, suspends it and destroys it. So a chat preview is never in
// m.live, where boots, eviction, reaping, drain and shutdown look. It is in
// m.borrowed while it serves, and the chat moves it in and out with the
// methods here.

// borrowedStopTimeout bounds the stop of a chat preview's serve steps. The
// stop runs while the chat ends, and a guest that does not answer must not
// keep the chat from ending.
const borrowedStopTimeout = 30 * time.Second

// borrowedVM is what a chat preview needs of the chat's sandbox: a way into
// the guest and the supervisor of the serve steps. *sandbox.Session is one.
type borrowedVM interface {
	DialGuest(ctx context.Context, port uint16) (net.Conn, error)
	CanDialGuest() bool
	Processes() sandbox.ProcessRunner
	GetRunner() sandbox.RunnerProxy
	BareRunner() sandbox.RunnerProxy
}

// borrowedSandbox gives a chat's VM the PreviewSandbox shape the manager
// holds. Its Close does nothing, so no path in the manager can destroy a VM
// that a chat owns. shellSessionID is the preview's own shell in the guest,
// apart from the agent's shell.
type borrowedSandbox struct {
	vm             borrowedVM
	shellSessionID string
}

var _ PreviewSandbox = (*borrowedSandbox)(nil)

func (b *borrowedSandbox) DialGuest(ctx context.Context, port uint16) (net.Conn, error) {
	return b.vm.DialGuest(ctx, port)
}
func (b *borrowedSandbox) Close()                           {}
func (b *borrowedSandbox) BareRunner() sandbox.RunnerProxy  { return b.vm.BareRunner() }
func (b *borrowedSandbox) GetRunner() sandbox.RunnerProxy   { return b.vm.GetRunner() }
func (b *borrowedSandbox) GetShellSessionID() string        { return b.shellSessionID }
func (b *borrowedSandbox) Processes() sandbox.ProcessRunner { return b.vm.Processes() }

// stopBorrowed stops the serve steps of a chat preview and closes its shell.
// The VM stays up, because it is the chat's. An instance without a config
// (see shellOnly) only closes its shell.
func (i *previewInstance) stopBorrowed() {
	if i.sandbox == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), borrowedStopTimeout)
	defer cancel()
	if i.cfg != nil {
		if err := preview.StopServices(ctx, i.sandbox.Processes(), i.cfg, i.previewID, preview.DefaultStopGrace); err != nil {
			slog.Warn("could not stop a chat preview's serve steps",
				"component", "preview", "preview", i.previewID, "error", err)
		}
	}
	if shell := i.sandbox.GetShellSessionID(); shell != "" {
		if runner := i.sandbox.GetRunner(); runner != nil {
			_, _ = runner.CloseSession(ctx, &v1.CloseSessionRequest{SessionId: shell})
		}
	}
}

// onVM reports whether the instance's shell is in vm. Only then can a guest
// call reach it: the shell of an instance on another VM went away with that
// VM, or is in a snapshot that no process runs now.
func (i *previewInstance) onVM(vm borrowedVM) bool {
	if i == nil || vm == nil {
		return false
	}
	b, ok := i.sandbox.(*borrowedSandbox)
	return ok && b.vm == vm
}

// shellOnly returns an instance that holds only the shell of i. Its close
// closes that shell and stops no serve steps, because the serve steps with
// the same process IDs can belong to a newer instance.
func (i *previewInstance) shellOnly() *previewInstance {
	return &previewInstance{sandbox: i.sandbox, borrowed: true, previewID: i.previewID}
}

// shellInstance is a shell-only instance for a preview shell that vm still
// has open, but that no instance of this process opened.
func shellInstance(vm borrowedVM, previewID, shell string) *previewInstance {
	return &previewInstance{
		sandbox:   &borrowedSandbox{vm: vm, shellSessionID: shell},
		borrowed:  true,
		previewID: previewID,
	}
}

// registerSession writes the record of a chat preview, which claims its
// hostnames. It runs before the chat's VM boots, so a name another preview
// holds is found at once (preview.ErrHostTaken) and the chat picks another
// label. A record that exists keeps its creation time.
func (m *previewManager) registerSession(ctx context.Context, p *preview.Preview) error {
	if !m.enabled() {
		return ErrPreviewsDisabled
	}
	now := m.now().UTC()
	if existing, err := m.store.Get(ctx, p.ID); err == nil {
		p.CreatedAt = existing.CreatedAt
	} else if !errors.Is(err, preview.ErrNotFound) {
		return err
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	return m.store.Put(ctx, p)
}

// markSession records where a chat preview's bring-up is. state is booting,
// stopped or failed; errText is the reason when it failed.
func (m *previewManager) markSession(ctx context.Context, id string, state preview.State, errText string) {
	if !m.enabled() {
		return
	}
	p, err := m.store.Get(ctx, id)
	if err != nil {
		return
	}
	p.State = state
	p.Error = errText
	p.StartedAt = time.Time{}
	p.UpdatedAt = m.now().UTC()
	if err := m.store.Put(ctx, p); err != nil {
		m.log.Warn("could not record a chat preview's state", "preview", id, "state", state, "error", err)
	}
}

// attachSession lets ingress route to a chat preview whose serve steps are
// up. The instance must be borrowed.
func (m *previewManager) attachSession(ctx context.Context, instance *previewInstance) error {
	if !m.enabled() {
		return ErrPreviewsDisabled
	}
	if !instance.borrowed {
		return errors.New("a chat preview must borrow the chat's VM")
	}
	id := instance.previewID
	p, err := m.store.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("read the chat preview's record: %w", err)
	}

	m.mu.Lock()
	if old := m.borrowed[id]; old != nil && old != instance {
		// Only the serve steps of the old instance stop; its VM is the
		// chat's.
		defer old.close()
	}
	m.borrowed[id] = instance
	m.mu.Unlock()

	now := m.now().UTC()
	p.State = preview.StateRunning
	p.Error = ""
	p.StartedAt = instance.startedAt
	p.UpdatedAt = now
	if p.LastRequestAt.IsZero() {
		p.LastRequestAt = now
	}
	if err := m.store.Put(ctx, p); err != nil {
		m.mu.Lock()
		if m.borrowed[id] == instance {
			delete(m.borrowed, id)
		}
		m.mu.Unlock()
		return fmt.Errorf("record the running chat preview: %w", err)
	}
	return nil
}

// detachSession stops routing to a chat preview and records it as stopped,
// without touching the guest. It is for a chat whose VM goes away or is
// suspended: a snapshot keeps the serve steps, and a destroyed VM takes them
// with it. The record and its hostnames stay, so a request still finds the
// chat's name and gets the holding page. It returns the serving half it took
// out of routing, or nil.
func (m *previewManager) detachSession(ctx context.Context, id string) *previewInstance {
	if !m.enabled() {
		return nil
	}
	instance := m.takeSession(id)
	m.markSession(ctx, id, preview.StateStopped, "")
	return instance
}

// takeSession takes a chat preview out of routing and returns its serving
// half, or nil. The record and the guest are left as they are; the caller
// decides what happens to both.
func (m *previewManager) takeSession(id string) *previewInstance {
	m.mu.Lock()
	instance := m.borrowed[id]
	delete(m.borrowed, id)
	gone := m.onInstanceGone
	m.mu.Unlock()
	if instance != nil && gone != nil {
		gone()
	}
	return instance
}

// removeSession ends a chat preview: it stops the serve steps while the VM is
// still up, then forgets the record, which frees the hostnames. A preview
// that does not exist is not an error.
func (m *previewManager) removeSession(ctx context.Context, id string) {
	if !m.enabled() {
		return
	}
	m.mu.Lock()
	instance := m.borrowed[id]
	delete(m.borrowed, id)
	delete(m.logs, id)
	gone := m.onInstanceGone
	m.mu.Unlock()
	if instance != nil {
		if gone != nil {
			gone()
		}
		instance.close()
	}
	if err := m.store.Delete(ctx, id); err != nil && !errors.Is(err, preview.ErrNotFound) {
		m.log.Warn("could not remove a chat preview's record", "preview", id, "error", err)
	}
}
