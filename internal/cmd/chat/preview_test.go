package chat

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
)

// previewFake answers the chat preview RPCs with what a spec sets, and
// records the sessions they name.
type previewFake struct {
	kvarnv1connect.UnimplementedOrchestratorServiceHandler

	mu         sync.Mutex
	status     *v1.SessionPreviewStatus
	restartErr error
	gets       []string
	restarts   []string
}

func (f *previewFake) serve() string {
	server := connect.NewServer()
	kvarnv1connect.RegisterOrchestratorServiceHandler(server, f)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	hs := httptest.NewServer(mux)
	DeferCleanup(func() {
		hs.CloseClientConnections()
		hs.Close()
	})
	return hs.URL
}

func (f *previewFake) GetSessionPreview(_ context.Context, req *v1.GetSessionPreviewRequest) (*v1.GetSessionPreviewResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, req.SessionId)
	return &v1.GetSessionPreviewResponse{Preview: f.status}, nil
}

func (f *previewFake) RestartSessionPreview(_ context.Context, req *v1.RestartSessionPreviewRequest) (*v1.RestartSessionPreviewResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts = append(f.restarts, req.SessionId)
	if f.restartErr != nil {
		return nil, f.restartErr
	}
	return &v1.RestartSessionPreviewResponse{Preview: f.status}, nil
}

var _ = Describe("kvarn chat preview", func() {
	var (
		fake        *previewFake
		flags       connectFlags
		out, errOut *bytes.Buffer
	)

	BeforeEach(func() {
		fake = &previewFake{}
		flags = connectFlags{Addr: fake.serve()}
		out, errOut = &bytes.Buffer{}, &bytes.Buffer{}
	})

	It("prints the state, the URLs and the serve steps", func() {
		fake.status = &v1.SessionPreviewStatus{
			State: v1.SessionPreviewState_SESSION_PREVIEW_STATE_READY,
			Sites: []*v1.SessionPreviewSite{
				{Name: "api", Url: "https://api-abc.preview.example.com"},
				{Name: "web", Url: "https://abc.preview.example.com"},
			},
			Processes: []*v1.SessionPreviewProcess{
				{Name: "web", Running: true},
				{Name: "worker", ExitCode: 2},
			},
		}
		cmd := &PreviewStatusCmd{connectFlags: flags, sessionArg: sessionArg{SessionID: "s1"}}
		Expect(cmd.run(context.Background(), out)).To(Succeed())
		Expect(fake.gets).To(Equal([]string{"s1"}))
		Expect(out.String()).To(Equal("Preview: ready\n" +
			"URLs:\n" +
			"  api  https://api-abc.preview.example.com\n" +
			"  web  https://abc.preview.example.com\n" +
			"Serve steps:\n" +
			"  web     running\n" +
			"  worker  exited with code 2\n"))
	})

	It("restarts the preview and prints the status after it", func() {
		fake.status = &v1.SessionPreviewStatus{
			State: v1.SessionPreviewState_SESSION_PREVIEW_STATE_READY,
			Sites: []*v1.SessionPreviewSite{{Name: "web", Url: "https://abc.preview.example.com"}},
		}
		cmd := &PreviewRestartCmd{connectFlags: flags, sessionArg: sessionArg{SessionID: "s1"}}
		Expect(cmd.run(context.Background(), out, errOut)).To(Succeed())
		Expect(fake.restarts).To(Equal([]string{"s1"}))
		Expect(errOut.String()).To(ContainSubstring("waits for its ready checks"))
		Expect(out.String()).To(HavePrefix("Preview: ready\n"))
	})

	It("fails when the restarted preview does not start, after it prints why", func() {
		fake.status = &v1.SessionPreviewStatus{
			State: v1.SessionPreviewState_SESSION_PREVIEW_STATE_FAILED,
			Error: `ready check "up" never passed`,
		}
		cmd := &PreviewRestartCmd{connectFlags: flags, sessionArg: sessionArg{SessionID: "s1"}}
		Expect(cmd.run(context.Background(), out, errOut)).To(MatchError(ContainSubstring("did not start again")))
		Expect(out.String()).To(ContainSubstring(`Error: ready check "up" never passed`))
	})

	It("passes on why the orchestrator refused the restart", func() {
		fake.restartErr = connect.NewError(connect.CodeFailedPrecondition, "session s1 is suspended; a restart does not resume the session")
		cmd := &PreviewRestartCmd{connectFlags: flags, sessionArg: sessionArg{SessionID: "s1"}, JSON: true}
		err := cmd.run(context.Background(), out, errOut)
		Expect(err).To(MatchError(ContainSubstring("does not resume")))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		Expect(out.String()).To(BeEmpty())
	})
})
