package orchestrator

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/preview"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/session"
)

// fakeChatVM stands in for the VM of a chat that serves a preview. Its guest
// is a local TCP address, and its process supervisor records which serve
// steps were stopped.
type fakeChatVM struct {
	addr  string
	guest *guestRecorder

	mu    sync.Mutex
	dials int
}

func newFakeChatVM(addr string) *fakeChatVM {
	return &fakeChatVM{addr: addr, guest: newGuestRecorder()}
}

func (f *fakeChatVM) DialGuest(ctx context.Context, _ uint16) (net.Conn, error) {
	f.mu.Lock()
	f.dials++
	f.mu.Unlock()
	if f.addr == "" {
		return nil, errors.New("not dialable in this spec")
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", f.addr)
}

func (f *fakeChatVM) CanDialGuest() bool               { return true }
func (f *fakeChatVM) Processes() sandbox.ProcessRunner { return f.guest }
func (f *fakeChatVM) GetRunner() sandbox.RunnerProxy   { return f.guest }
func (f *fakeChatVM) BareRunner() sandbox.RunnerProxy  { return nil }

func (f *fakeChatVM) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

// chatPreviewConfig is a kvarn.yml with one serve step, so stopping the
// preview has a process to stop.
func chatPreviewConfig() *projconfig.Config {
	return &projconfig.Config{Preview: projconfig.Preview{
		Sites: map[string]projconfig.PreviewSite{"web": {Port: 3000}},
		Serve: []projconfig.PreviewProcess{{Name: "web", Run: "npm start"}},
	}}
}

// putChatPreview writes the record of a chat preview that does not serve.
func putChatPreview(ctx context.Context, store preview.Store, sessionID, host string) *preview.Preview {
	GinkgoHelper()
	p := &preview.Preview{
		ID:                   preview.SessionPreviewID(sessionID),
		Project:              "proj",
		Ref:                  "main",
		InteractiveSessionID: sessionID,
		State:                preview.StateStopped,
		Sites:                []preview.Site{{Name: "web", Host: host, Port: 3000}},
	}
	Expect(store.Put(ctx, p)).To(Succeed())
	return p
}

// borrowedInstance is the in-memory half of a chat preview on vm.
func borrowedInstance(id string, vm *fakeChatVM) *previewInstance {
	return &previewInstance{
		sandbox:   &borrowedSandbox{vm: vm, shellSessionID: "preview-shell"},
		sites:     []preview.Site{{Name: "web", Host: "web-chat.preview.example.com", Port: 3000}},
		cfg:       chatPreviewConfig(),
		borrowed:  true,
		previewID: id,
		startedAt: time.Now().UTC(),
	}
}

var _ = Describe("Chat previews in the preview manager", func() {
	const chatHost = "web-ab12cd34.preview.example.com"

	var (
		ctx    context.Context
		store  preview.Store
		clock  *fakePreviewClock
		booter *fakeBooter
		mgr    *previewManager
		vm     *fakeChatVM
		chatID string
	)

	BeforeEach(func() {
		ctx = context.Background()
		store = preview.NewMemStore()
		clock = newPreviewClock()
		booter = newFakeBooter()
		mgr = newPreviewManager(store, PreviewPolicy{
			Domain:        "preview.example.com",
			MaxConcurrent: 1,
			IdleTimeout:   time.Minute,
			MaxLifetime:   time.Hour,
		}, booter.boot)
		mgr.now = clock.Now
		vm = newFakeChatVM("")

		p := putChatPreview(ctx, store, "chat-1", chatHost)
		chatID = p.ID
		Expect(mgr.attachSession(ctx, borrowedInstance(chatID, vm))).To(Succeed())
	})

	It("never boots, evicts, reaps, drains or stops the VM of a chat", func() {
		_, err := mgr.Ensure(ctx, chatID)
		Expect(err).To(MatchError(ErrSessionPreview))
		_, err = mgr.EnsureNow(ctx, chatID)
		Expect(err).To(MatchError(ErrSessionPreview))
		Expect(booter.bootCount(chatID)).To(BeZero())

		// The only slot goes to a ref preview without evicting the chat.
		ref, err := mgr.Register(ctx, "proj", "main", previewOrigin{})
		Expect(err).NotTo(HaveOccurred())
		_, err = mgr.Ensure(ctx, ref.ID)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool { return mgr.IsLive(ref.ID) }).Should(BeTrue())
		Expect(mgr.IsLive(chatID)).To(BeTrue())

		// Idle and lifetime reaping take the ref preview only.
		clock.advance(2 * time.Hour)
		mgr.Reap(ctx)
		Expect(mgr.IsLive(ref.ID)).To(BeFalse())
		Expect(mgr.IsLive(chatID)).To(BeTrue())

		Expect(mgr.Stop(ctx, chatID, "by request")).To(MatchError(ErrSessionPreview))
		Expect(mgr.Remove(ctx, chatID)).To(MatchError(ErrSessionPreview))

		mgr.SetDraining(ctx, true)
		mgr.Shutdown(ctx)
		Expect(mgr.IsLive(chatID)).To(BeTrue())
		Expect(vm.guest.stoppedProcesses()).To(BeEmpty(), "nothing stopped the chat's serve steps")

		got, err := store.Get(ctx, chatID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.State).To(Equal(preview.StateRunning))
	})

	It("stops routing when the chat's VM goes away, and keeps the hostnames", func() {
		mgr.detachSession(ctx, chatID)

		Expect(mgr.IsLive(chatID)).To(BeFalse())
		Expect(vm.guest.stoppedProcesses()).To(BeEmpty(), "a suspend keeps the serve steps in the snapshot")
		got, err := store.FindByHost(ctx, chatHost)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.State).To(Equal(preview.StateStopped))
	})

	It("stops the serve steps and frees the hostnames when the chat ends", func() {
		mgr.removeSession(ctx, chatID)

		Expect(mgr.IsLive(chatID)).To(BeFalse())
		Expect(vm.guest.stoppedProcesses()).To(Equal([]string{chatID + "/serve-0"}))
		_, err := store.FindByHost(ctx, chatHost)
		Expect(err).To(MatchError(preview.ErrNotFound))
	})

	It("leaves the state archive of the chat's branch alone", func() {
		mgr.ResetState(ctx, chatID)
		got, err := store.Get(ctx, chatID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.IsSession()).To(BeTrue())
	})
})

var _ = Describe("Chat previews in ingress", func() {
	const chatHost = "build-ab12cd34.preview.example.com"

	var (
		ctx        context.Context
		svc        *Service
		store      preview.Store
		sessionMgr session.Manager
		upstream   *httptest.Server
		ingress    *httptest.Server
		booted     int
		resolved   int
		mu         sync.Mutex
	)

	getPath := func(path, accept string) *http.Response {
		GinkgoHelper()
		req, err := http.NewRequest(http.MethodGet, ingress.URL+path, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Host = chatHost
		req.Header.Set("Accept", accept)
		resp, err := ingress.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { resp.Body.Close() })
		return resp
	}
	get := func(accept string) *http.Response {
		GinkgoHelper()
		return getPath("/", accept)
	}
	// chat records an interactive session in state, and returns its ID.
	chat := func(state session.State) string {
		GinkgoHelper()
		sess, err := sessionMgr.Create(ctx, session.CreateParams{
			ProjectName: "proj", Prompt: "p", Mode: "interactive", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		sessionMgr.UpdateState(ctx, sess.ID, state, "")
		return sess.ID
	}
	bodyOf := func(resp *http.Response) string {
		GinkgoHelper()
		b, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}

	BeforeEach(func() {
		ctx = context.Background()
		booted, resolved = 0, 0
		upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("hello from the chat"))
		}))
		DeferCleanup(upstream.Close)

		store = preview.NewMemStore()
		sessionMgr = session.NewManager(session.NewMemStore())
		svc = NewServiceWithOpts(ServiceOpts{
			PreviewStore:  store,
			PreviewPolicy: PreviewPolicy{Domain: "preview.example.com"},
			SessionMgr:    sessionMgr,
		})
		DeferCleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			svc.Shutdown(c)
		})
		svc.previews.boot = func(context.Context, *preview.Preview, *preview.LogBuffer) (*previewBoot, error) {
			mu.Lock()
			booted++
			mu.Unlock()
			return nil, errors.New("no boots in this spec")
		}
		// An auto-start route that would claim every name in the domain, as a
		// `{pr}.{domain}` pattern does for a name of one label.
		svc.previews.auto = newAutoStarter(func(context.Context, string) (previewTarget, error) {
			mu.Lock()
			resolved++
			mu.Unlock()
			return previewTarget{Project: "proj", Ref: "feature", PR: "12"}, nil
		}, time.Now)

		ingress = httptest.NewServer(PreviewIngressHandler(svc))
		DeferCleanup(ingress.Close)
	})

	It("shows the holding page for a suspended chat to a request nobody made, and starts nothing", func() {
		putChatPreview(ctx, store, chat(session.StateSuspended), chatHost)

		resp := get("application/json")
		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(bodyOf(resp)).To(ContainSubstring("Preview not running"))

		status := getPath(previewStatusPath, "application/json")
		Expect(status.StatusCode).To(Equal(http.StatusOK))
		Expect(bodyOf(status)).To(ContainSubstring(`"phase":"Chat suspended"`))

		mu.Lock()
		defer mu.Unlock()
		Expect(resolved).To(BeZero(), "the chat's name is not handed to an auto-start route")
		Expect(booted).To(BeZero())
		_, err := store.Get(ctx, preview.ID("proj", "feature"))
		Expect(err).To(MatchError(preview.ErrNotFound))
	})

	It("answers not found for a chat that has ended or does not exist", func() {
		putChatPreview(ctx, store, chat(session.StateCompleted), chatHost)
		resp := get("text/html")
		Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
		Expect(bodyOf(resp)).To(ContainSubstring("No preview here"))

		putChatPreview(ctx, store, "chat-gone", "build-gone0000.preview.example.com")
		req, err := http.NewRequest(http.MethodGet, ingress.URL+"/", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Host = "build-gone0000.preview.example.com"
		req.Header.Set("Accept", "text/html")
		gone, err := ingress.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer gone.Body.Close()
		Expect(gone.StatusCode).To(Equal(http.StatusNotFound))
	})

	It("says so when the chat's preview did not start", func() {
		p := putChatPreview(ctx, store, chat(session.StateAwaitingInput), chatHost)
		p.State = preview.StateFailed
		p.Error = "ready check \"web\" never passed"
		Expect(store.Put(ctx, p)).To(Succeed())

		resp := get("text/html")
		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
		body := bodyOf(resp)
		Expect(body).To(ContainSubstring("did not start"))
		Expect(body).NotTo(ContainSubstring("never passed"))
	})

	It("routes the chat's hostname into the chat's VM", func() {
		p := putChatPreview(ctx, store, "chat-1", chatHost)
		vm := newFakeChatVM(strings.TrimPrefix(upstream.URL, "http://"))
		Expect(svc.previews.attachSession(ctx, borrowedInstance(p.ID, vm))).To(Succeed())

		resp := get("text/html")
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(bodyOf(resp)).To(Equal("hello from the chat"))
		Expect(vm.dialCount()).To(Equal(1))
	})
})
