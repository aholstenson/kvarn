package orchestrator_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/session"
)

// previewSnapSandbox is a suspendable chat VM that can serve a preview. Its
// guest connections go to a local address, and its serve steps only record
// that they run.
type previewSnapSandbox struct {
	*snapSandbox
	procs     *serveProcesses
	guestAddr string
}

func (s *previewSnapSandbox) DialGuest(ctx context.Context, _ uint16) (net.Conn, error) {
	if s.guestAddr == "" {
		return nil, errors.New("no guest network in this spec")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", s.guestAddr)
}
func (s *previewSnapSandbox) CanDialGuest() bool               { return true }
func (s *previewSnapSandbox) Processes() sandbox.ProcessRunner { return s.procs }
func (s *previewSnapSandbox) BareRunner() sandbox.RunnerProxy  { return nil }

// serveProcesses is the process supervisor of a preview VM. A running serve
// step is the marker file, which the ready check of chatPreviewYML tests for.
type serveProcesses struct {
	marker string

	mu      sync.Mutex
	starts  []string
	stops   []string
	running map[string]string
}

func newServeProcesses(marker string) *serveProcesses {
	return &serveProcesses{marker: marker, running: map[string]string{}}
}

func (p *serveProcesses) StartProcess(_ context.Context, req *v1.StartProcessRequest, _ sandbox.OutputCallback, _ sandbox.ProcessExitCallback) (*v1.StartProcessResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts = append(p.starts, req.ProcessId)
	p.running[req.ProcessId] = req.Name
	return &v1.StartProcessResponse{ProcessId: req.ProcessId}, os.WriteFile(p.marker, nil, 0o644)
}

func (p *serveProcesses) StopProcess(_ context.Context, req *v1.StopProcessRequest) (*v1.StopProcessResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stops = append(p.stops, req.ProcessId)
	if _, ok := p.running[req.ProcessId]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("process %q not found", req.ProcessId))
	}
	delete(p.running, req.ProcessId)
	_ = os.Remove(p.marker)
	return &v1.StopProcessResponse{}, nil
}

func (p *serveProcesses) ListProcesses(context.Context, *v1.ListProcessesRequest) (*v1.ListProcessesResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.running))
	for id := range p.running {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	resp := &v1.ListProcessesResponse{}
	for _, id := range ids {
		resp.Processes = append(resp.Processes, &v1.ProcessInfo{ProcessId: id, Name: p.running[id], Running: true})
	}
	return resp, nil
}

func (p *serveProcesses) counts() (starts, stops int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.starts), len(p.stops)
}

// chatPreviewYML is a kvarn.yml whose chats serve a preview with one serve
// step. Its ready check passes while the marker file exists.
func chatPreviewYML(marker, extra string) string {
	return `version: 1
preview:
  interactive:
    enabled: true
  sites:
    web:
      port: 3000
      session_host: "build-{session}.{domain}"
  serve:
    - name: web
      run: npm start
  ready:
    - name: up
      run: "test -f ` + marker + `"
` + extra
}

var _ = Describe("Chat previews across the life of a chat", func() {
	var (
		h        *chatHarness
		env      *suspendEnv
		upstream *httptest.Server
	)

	BeforeEach(func() {
		h = newChatHarness()
		env = h.env
		env.previewStore = preview.NewMemStore()
		env.previewPolicy = orchestrator.PreviewPolicy{Domain: "preview.example.com"}
		env.previewVMs = true
		upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("hello from the chat"))
		}))
		DeferCleanup(upstream.Close)
		env.guestAddr = strings.TrimPrefix(upstream.URL, "http://")
		env.commitFile("kvarn.yml", chatPreviewYML(env.servingMarker(), ""))
		DeferCleanup(orchestrator.SetPreviewRecheckForTest(1, 10*time.Millisecond))
	})

	previewStates := func(id string) func() []session.PreviewEventState {
		return func() []session.PreviewEventState {
			var out []session.PreviewEventState
			for _, e := range h.events(id) {
				if pe, ok := e.(session.PreviewEvent); ok {
					out = append(out, pe.State)
				}
			}
			return out
		}
	}
	resumes := func(id string) []session.LifecycleEvent {
		var out []session.LifecycleEvent
		for _, e := range h.events(id) {
			if le, ok := e.(session.LifecycleEvent); ok && le.Phase == session.LifecycleResumed {
				out = append(out, le)
			}
		}
		return out
	}
	hostOf := func(id string) string {
		GinkgoHelper()
		label := h.session(id).PreviewLabel
		Expect(label).NotTo(BeEmpty())
		return "build-" + label + ".preview.example.com"
	}
	recordState := func(id string) func() preview.State {
		return func() preview.State {
			p, err := env.previewStore.Get(h.ctx, preview.SessionPreviewID(id))
			if err != nil {
				return ""
			}
			return p.State
		}
	}
	// startWithPreview starts a chat and waits until it waits for input and
	// its preview is ready.
	startWithPreview := func(svc *orchestrator.Service) string {
		GinkgoHelper()
		id := h.startIdle(svc)
		Eventually(previewStates(id), "20s").Should(ContainElement(session.PreviewReady))
		return id
	}
	ingressFor := func(svc *orchestrator.Service) string {
		srv := httptest.NewServer(orchestrator.PreviewIngressHandler(svc))
		DeferCleanup(srv.Close)
		return srv.URL
	}
	// visit requests the chat's preview, as a person who opens it when
	// attention is set, or as a page's own poll when it is not.
	visit := func(base, host string, attention bool) (int, string) {
		GinkgoHelper()
		req, err := http.NewRequest(http.MethodGet, base+"/", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Host = host
		if attention {
			req.Header.Set("Accept", "text/html")
			req.Header.Set("Sec-Fetch-Dest", "document")
			req.Header.Set("Sec-Fetch-Mode", "navigate")
		} else {
			req.Header.Set("Accept", "application/json")
			req.Header.Set("Sec-Fetch-Dest", "empty")
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(body)
	}
	serves := func(base, host string) func() string {
		return func() string {
			code, body := visit(base, host, false)
			if code != http.StatusOK {
				return ""
			}
			return body
		}
	}
	suspend := func(svc *orchestrator.Service, id string) {
		GinkgoHelper()
		_, err := svc.SuspendSession(h.ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateSuspended)
	}
	resume := func(svc *orchestrator.Service, id string) {
		GinkgoHelper()
		_, err := svc.ResumeSession(h.ctx, &v1.ResumeSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateAwaitingInput)
	}

	Describe("resume", func() {
		It("brings the preview back after a cold resume", func() {
			env.provider.unsupported = true
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			base := ingressFor(svc)
			id := startWithPreview(svc)
			host := hostOf(id)
			Eventually(serves(base, host), "10s").Should(Equal("hello from the chat"))

			suspend(svc, id)
			Expect(recordState(id)()).To(Equal(preview.StateStopped))
			Expect(serves(base, host)()).To(BeEmpty())

			resume(svc, id)
			Eventually(previewStates(id), "20s").Should(Equal([]session.PreviewEventState{
				session.PreviewStarting, session.PreviewReady, session.PreviewStopped,
				session.PreviewStarting, session.PreviewReady,
			}))
			Eventually(recordState(id)).Should(Equal(preview.StateRunning))
			Eventually(serves(base, host), "10s").Should(Equal("hello from the chat"))

			vms := env.previewSandboxes()
			Expect(vms).To(HaveLen(2), "a cold resume boots a new VM")
			starts, _ := vms[1].procs.counts()
			Expect(starts).To(Equal(1))
		})

		It("routes to the same servers after a snapshot resume when they still answer", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			base := ingressFor(svc)
			id := startWithPreview(svc)
			host := hostOf(id)

			suspend(svc, id)
			resume(svc, id)
			Eventually(previewStates(id), "20s").Should(Equal([]session.PreviewEventState{
				session.PreviewStarting, session.PreviewReady, session.PreviewStopped,
				session.PreviewStarting, session.PreviewReady,
			}))
			Eventually(serves(base, host), "10s").Should(Equal("hello from the chat"))

			vms := env.previewSandboxes()
			Expect(vms).To(HaveLen(1))
			starts, stops := vms[0].procs.counts()
			Expect(starts).To(Equal(1), "the serve steps are not started again")
			Expect(stops).To(BeZero())
		})

		It("starts the servers again after a snapshot resume when they do not answer", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)

			suspend(svc, id)
			Expect(os.Remove(env.servingMarker())).To(Succeed())
			resume(svc, id)
			Eventually(previewStates(id), "20s").Should(HaveLen(5))
			Expect(previewStates(id)()[4]).To(Equal(session.PreviewReady))

			vms := env.previewSandboxes()
			Expect(vms).To(HaveLen(1))
			starts, stops := vms[0].procs.counts()
			Expect(starts).To(Equal(2))
			Expect(stops).To(Equal(1))
		})
	})

	Describe("idle", func() {
		It("does not suspend a chat while a person looks at its preview", func() {
			svc := env.boot(orchestrator.InteractivePolicy{IdleSuspend: 600 * time.Millisecond}, nil)
			base := ingressFor(svc)
			id := startWithPreview(svc)
			host := hostOf(id)

			until := time.Now().Add(1500 * time.Millisecond)
			for time.Now().Before(until) {
				code, _ := visit(base, host, true)
				Expect(code).To(Equal(http.StatusOK))
				Expect(h.state(id)()).To(Equal(session.StateAwaitingInput))
				time.Sleep(100 * time.Millisecond)
			}

			// Requests that a page makes by itself do not keep it.
			stopBackground := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				for {
					select {
					case <-stopBackground:
						return
					case <-time.After(50 * time.Millisecond):
						visit(base, host, false)
					}
				}
			}()
			h.settlesAs(id, session.StateSuspended)
			close(stopBackground)
			<-done
		})
	})

	Describe("resume on visit", func() {
		It("resumes a suspended chat once when people visit its preview", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			base := ingressFor(svc)
			id := startWithPreview(svc)
			host := hostOf(id)
			suspend(svc, id)

			code, body := visit(base, host, false)
			Expect(code).To(Equal(http.StatusServiceUnavailable))
			Expect(body).To(ContainSubstring("Preview not running"))
			Consistently(h.state(id), "300ms").Should(Equal(session.StateSuspended))

			var wg sync.WaitGroup
			for range 5 {
				wg.Add(1)
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					code, _ := visit(base, host, true)
					Expect(code).To(Equal(http.StatusServiceUnavailable))
				}()
			}
			wg.Wait()
			Eventually(serves(base, host), "20s").Should(Equal("hello from the chat"))
			h.settlesAs(id, session.StateAwaitingInput)

			got := resumes(id)
			Expect(got).To(HaveLen(1))
			Expect(got[0].Reason).To(Equal("preview"))
		})

		It("does not try again on every visit after a resume failed", func() {
			env.provider.unsupported = true
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			base := ingressFor(svc)
			id := startWithPreview(svc)
			host := hostOf(id)
			suspend(svc, id)

			env.failBoots.Store(true)
			before := env.boots.Load()
			code, body := visit(base, host, true)
			Expect(code).To(Equal(http.StatusServiceUnavailable))
			Expect(body).To(ContainSubstring("Resuming the chat"))
			Eventually(h.message(id), "20s").Should(ContainSubstring("Resume failed"))
			Expect(env.boots.Load()).To(BeNumerically(">", before))

			Eventually(func() string {
				_, body := visit(base, host, true)
				return body
			}, "10s").Should(ContainSubstring("The chat did not resume"))
			tried := env.boots.Load()
			for range 3 {
				_, body := visit(base, host, true)
				Expect(body).To(ContainSubstring("The chat did not resume"))
			}
			Expect(env.boots.Load()).To(Equal(tried), "no visit boots the VM again")
			Expect(resumes(id)).To(BeEmpty())
		})

		It("resumes the chat on a visit after the orchestrator restarted", func() {
			first := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(first)
			host := hostOf(id)
			stop(first)
			h.settlesAs(id, session.StateSuspended)

			// A process that died left the record as it was.
			p, err := env.previewStore.Get(h.ctx, preview.SessionPreviewID(id))
			Expect(err).NotTo(HaveOccurred())
			p.State = preview.StateRunning
			Expect(env.previewStore.Put(h.ctx, p)).To(Succeed())

			second := env.boot(orchestrator.InteractivePolicy{}, nil)
			Expect(second.ReconcilePreviewsForTest(h.ctx)).To(Succeed())
			Expect(recordState(id)()).To(Equal(preview.StateStopped))
			got, err := env.previewStore.FindByHost(h.ctx, host)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.InteractiveSessionID).To(Equal(id), "the hostname still routes to the chat")

			base := ingressFor(second)
			code, body := visit(base, host, true)
			Expect(code).To(Equal(http.StatusServiceUnavailable))
			Expect(body).To(ContainSubstring("Resuming the chat"))
			Eventually(serves(base, host), "20s").Should(Equal("hello from the chat"))

			Expect(env.reattachCount()).To(Equal(1))
			Expect(resumes(id)[len(resumes(id))-1].Reason).To(Equal("preview"))
			vms := env.previewSandboxes()
			starts, _ := vms[len(vms)-1].procs.counts()
			Expect(starts).To(Equal(1), "the serve steps start again under this process")

			// The guest kept the preview shell of the first process across
			// the snapshot; the new bring-up closes it.
			Eventually(func() int {
				open, _ := env.shellsOf(vms[len(vms)-1])
				return open
			}).Should(Equal(2), "the agent's shell and one preview shell")
			_, created := env.shellsOf(vms[len(vms)-1])
			Expect(created).To(Equal(3), "one preview shell for each process")
		})
	})

	Describe("the preview RPCs", func() {
		It("reports the preview of a live chat and restarts it", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)
			url := "https://" + hostOf(id)

			got, err := svc.GetSessionPreview(h.ctx, &v1.GetSessionPreviewRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Preview.State).To(Equal(v1.SessionPreviewState_SESSION_PREVIEW_STATE_READY))
			Expect(got.Preview.Sites).To(HaveLen(1))
			Expect(got.Preview.Sites[0].Name).To(Equal("web"))
			Expect(got.Preview.Sites[0].Url).To(Equal(url))
			Expect(got.Preview.Processes).To(HaveLen(1))
			Expect(got.Preview.Processes[0].Name).To(Equal("web"))
			Expect(got.Preview.Processes[0].Running).To(BeTrue())

			restarted, err := svc.RestartSessionPreview(h.ctx, &v1.RestartSessionPreviewRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(restarted.Preview.State).To(Equal(v1.SessionPreviewState_SESSION_PREVIEW_STATE_READY))
			Expect(restarted.Preview.Error).To(BeEmpty())
			Expect(previewStates(id)()).To(Equal([]session.PreviewEventState{
				session.PreviewStarting, session.PreviewReady,
				session.PreviewStarting, session.PreviewReady,
			}))
			starts, stops := env.previewSandboxes()[0].procs.counts()
			Expect(starts).To(Equal(2))
			Expect(stops).To(Equal(1))
		})

		It("reports a restart whose ready checks fail in the status", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)
			DeferCleanup(orchestrator.SetPreviewReadyForTest(1, 10*time.Millisecond))
			vm := env.previewSandboxes()[0]
			vm.procs.mu.Lock()
			vm.procs.marker = env.servingMarker() + ".elsewhere"
			vm.procs.mu.Unlock()
			Expect(os.Remove(env.servingMarker())).To(Succeed())

			resp, err := svc.RestartSessionPreview(h.ctx, &v1.RestartSessionPreviewRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Preview.State).To(Equal(v1.SessionPreviewState_SESSION_PREVIEW_STATE_FAILED))
			Expect(resp.Preview.Error).To(ContainSubstring(`ready check "up" never passed`))
		})

		It("does not resume a suspended chat to restart its preview", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)
			suspend(svc, id)

			_, err := svc.RestartSessionPreview(h.ctx, &v1.RestartSessionPreviewRequest{SessionId: id})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			Expect(err.Error()).To(ContainSubstring("does not resume"))
			Consistently(h.state(id), "300ms").Should(Equal(session.StateSuspended))
			Expect(resumes(id)).To(BeEmpty())

			got, err := svc.GetSessionPreview(h.ctx, &v1.GetSessionPreviewRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Preview.State).To(Equal(v1.SessionPreviewState_SESSION_PREVIEW_STATE_STOPPED))
			Expect(got.Preview.Processes).To(BeEmpty())
			Expect(got.Preview.Sites).To(HaveLen(1))
			Expect(got.Preview.Sites[0].Url).To(Equal("https://" + hostOf(id)))
		})

		It("refuses both calls for a chat that serves no preview", func() {
			env.commitFile("kvarn.yml", "version: 1\n")
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)

			_, err := svc.GetSessionPreview(h.ctx, &v1.GetSessionPreviewRequest{SessionId: id})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			Expect(err.Error()).To(ContainSubstring("serves no preview"))
			_, err = svc.RestartSessionPreview(h.ctx, &v1.RestartSessionPreviewRequest{SessionId: id})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			Expect(err.Error()).To(ContainSubstring("serves no preview"))
		})
	})

	Describe("preview shells", func() {
		openShells := func(vm *previewSnapSandbox) func() int {
			return func() int {
				open, _ := env.shellsOf(vm)
				return open
			}
		}
		restart := func(svc *orchestrator.Service, id string) *v1.SessionPreviewStatus {
			GinkgoHelper()
			resp, err := svc.RestartSessionPreview(h.ctx, &v1.RestartSessionPreviewRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			return resp.Preview
		}

		It("keeps one preview shell open through restarts and resumes, and none after the end", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)
			vm := env.previewSandboxes()[0]
			Expect(openShells(vm)()).To(Equal(2), "the agent's shell and the preview shell")

			for range 2 {
				Expect(restart(svc, id).State).To(Equal(v1.SessionPreviewState_SESSION_PREVIEW_STATE_READY))
				Expect(openShells(vm)()).To(Equal(2))
			}

			By("resuming from a snapshot whose servers still answer")
			_, before := env.shellsOf(vm)
			suspend(svc, id)
			resume(svc, id)
			Eventually(recordState(id), "10s").Should(Equal(preview.StateRunning))
			_, after := env.shellsOf(vm)
			Expect(after).To(Equal(before), "the recheck uses the kept shell again")
			Expect(openShells(vm)()).To(Equal(2))

			By("resuming from a snapshot whose servers do not answer")
			suspend(svc, id)
			Expect(os.Remove(env.servingMarker())).To(Succeed())
			resume(svc, id)
			Eventually(recordState(id), "10s").Should(Equal(preview.StateRunning))
			Expect(openShells(vm)()).To(Equal(2))

			By("ending the chat")
			_, err := svc.EndSession(h.ctx, &v1.EndSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			h.settlesAs(id, session.StateCompleted)
			Eventually(openShells(vm)).Should(Equal(1), "only the agent's shell, which the VM takes with it")
		})

		It("opens one preview shell on the new VM of a cold resume", func() {
			env.provider.unsupported = true
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)
			suspend(svc, id)
			resume(svc, id)
			Eventually(recordState(id), "10s").Should(Equal(preview.StateRunning))

			vms := env.previewSandboxes()
			Expect(vms).To(HaveLen(2))
			Expect(openShells(vms[1])()).To(Equal(2))
		})

		It("keeps the kept shell when a suspend stops the recheck that uses it", func() {
			slow := env.servingMarker() + ".slow"
			env.commitFile("kvarn.yml", chatPreviewYML(env.servingMarker(), "")+
				"    - name: slow\n      run: \"test ! -f "+slow+" || sleep 3\"\n")
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)
			vm := env.previewSandboxes()[0]
			suspend(svc, id)

			Expect(os.WriteFile(slow, nil, 0o644)).To(Succeed())
			resume(svc, id)
			// The recheck waits in its slow check when the suspend stops it.
			suspend(svc, id)
			Expect(os.Remove(slow)).To(Succeed())
			resume(svc, id)
			Eventually(recordState(id), "10s").Should(Equal(preview.StateRunning))

			Expect(openShells(vm)()).To(Equal(2), "the agent's shell and one preview shell")
		})
	})

	Describe("submit", func() {
		It("keeps the preview serving through a submit and its validation", func() {
			env.commitFile("kvarn.yml", chatPreviewYML(env.servingMarker(),
				"validation:\n  required:\n    - name: Check\n      run: \"true\"\n"))
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			base := ingressFor(svc)
			id := startWithPreview(svc)
			host := hostOf(id)

			h.submit(svc, id)
			Eventually(h.message(id), "20s").Should(ContainSubstring("Submitted"))

			Expect(previewStates(id)()).To(Equal([]session.PreviewEventState{
				session.PreviewStarting, session.PreviewReady,
			}))
			Expect(recordState(id)()).To(Equal(preview.StateRunning))
			starts, stops := env.previewSandboxes()[0].procs.counts()
			Expect(starts).To(Equal(1))
			Expect(stops).To(BeZero())
			Expect(serves(base, host)()).To(Equal("hello from the chat"))
		})
	})

	Describe("the agent's preview tool", func() {
		It("is given to the agent only when the chat serves a preview", func() {
			env.commitFile("kvarn.yml", "version: 1\n")
			var got *agent.ChatPreview
			seen := make(chan struct{}, 1)
			env.chat.inTurn = func(_ context.Context, actx *agent.Context) {
				got = actx.Preview
				seen <- struct{}{}
			}
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			h.startIdle(svc)
			Eventually(seen).Should(Receive())
			Expect(got).To(BeNil())
		})

		It("reports, shows the logs of and restarts the preview from inside a turn", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)

			type outcome struct {
				preview   *agent.ChatPreview
				status    agent.PreviewStatus
				logs      string
				restarted agent.PreviewStatus
				err       error
			}
			results := make(chan outcome, 1)
			env.chat.mu.Lock()
			env.chat.inTurn = func(ctx context.Context, actx *agent.Context) {
				o := outcome{preview: actx.Preview}
				if actx.Preview == nil {
					results <- o
					return
				}
				control := actx.Preview.Control
				if o.status, o.err = control.Status(ctx); o.err == nil {
					o.logs, o.err = control.Logs(ctx, 50)
				}
				if o.err == nil {
					o.restarted, o.err = control.Restart(ctx)
				}
				results <- o
			}
			env.chat.mu.Unlock()
			h.turn(svc, id, "check the preview")

			var o outcome
			Eventually(results).Should(Receive(&o))
			Expect(o.err).NotTo(HaveOccurred())
			Expect(o.preview.Sites).To(ConsistOf(agent.PreviewSite{
				Name: "web", URL: "https://" + hostOf(id), Port: 3000,
			}))
			Expect(o.status.State).To(Equal("ready"))
			Expect(o.status.Processes).To(ConsistOf(agent.PreviewProcess{Name: "web", Running: true}))
			Expect(o.logs).To(ContainSubstring("==> starting web"))
			Expect(o.restarted.State).To(Equal("ready"))
			Expect(o.restarted.Error).To(BeEmpty())

			Expect(previewStates(id)()).To(Equal([]session.PreviewEventState{
				session.PreviewStarting, session.PreviewReady,
				session.PreviewStarting, session.PreviewReady,
			}))
			starts, stops := env.previewSandboxes()[0].procs.counts()
			Expect(starts).To(Equal(2))
			Expect(stops).To(Equal(1))
		})

		It("reports a restart whose ready checks fail", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startWithPreview(svc)
			marker := env.servingMarker()

			type outcome struct {
				status agent.PreviewStatus
				err    error
			}
			results := make(chan outcome, 1)
			env.chat.mu.Lock()
			env.chat.inTurn = func(ctx context.Context, actx *agent.Context) {
				if actx.Preview == nil {
					results <- outcome{err: errors.New("the agent has no preview")}
					return
				}
				// The serve step starts again but never answers.
				vm := env.previewSandboxes()[0]
				vm.procs.mu.Lock()
				vm.procs.marker = marker + ".elsewhere"
				vm.procs.mu.Unlock()
				_ = os.Remove(marker)
				st, err := actx.Preview.Control.Restart(ctx)
				results <- outcome{status: st, err: err}
			}
			env.chat.mu.Unlock()
			DeferCleanup(orchestrator.SetPreviewReadyForTest(1, 10*time.Millisecond))
			h.turn(svc, id, "restart the preview")

			var o outcome
			Eventually(results, "20s").Should(Receive(&o))
			Expect(o.err).NotTo(HaveOccurred())
			st := o.status
			Expect(st.State).To(Equal("failed"))
			Expect(st.Error).To(ContainSubstring(`ready check "up" never passed`))
			Expect(previewStates(id)()).To(HaveExactElements(
				session.PreviewStarting, session.PreviewReady,
				session.PreviewStarting, session.PreviewFailed))
		})
	})
})
