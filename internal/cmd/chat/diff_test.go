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

// diffFake answers the diff and file RPCs with what a spec sets, and records
// the requests.
type diffFake struct {
	kvarnv1connect.UnimplementedOrchestratorServiceHandler

	mu       sync.Mutex
	diff     *v1.GetSessionDiffResponse
	watched  []*v1.GetSessionDiffResponse
	file     *v1.GetSessionFileResponse
	diffReqs []*v1.GetSessionDiffRequest
	fileReqs []*v1.GetSessionFileRequest
}

func (f *diffFake) serve() string {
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

func (f *diffFake) GetSessionDiff(_ context.Context, req *v1.GetSessionDiffRequest) (*v1.GetSessionDiffResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffReqs = append(f.diffReqs, req)
	return f.diff, nil
}

func (f *diffFake) WatchSessionDiff(_ context.Context, _ *v1.WatchSessionDiffRequest, stream kvarnv1connect.OrchestratorServiceWatchSessionDiffServerStream) error {
	for _, resp := range f.watched {
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
	return nil
}

func (f *diffFake) GetSessionFile(_ context.Context, req *v1.GetSessionFileRequest) (*v1.GetSessionFileResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fileReqs = append(f.fileReqs, req)
	return f.file, nil
}

var _ = Describe("kvarn chat diff and file", func() {
	var (
		fake        *diffFake
		addr        string
		out, errOut *bytes.Buffer
	)

	BeforeEach(func() {
		fake = &diffFake{}
		addr = fake.serve()
		out, errOut = &bytes.Buffer{}, &bytes.Buffer{}
	})

	It("asks for the live workspace with --live and says when it fell back", func() {
		fake.diff = &v1.GetSessionDiffResponse{
			Diff:           "diff --git a/a.go b/a.go\n+x\n",
			ChangedPaths:   []string{"a.go"},
			Source:         v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT,
			FallbackReason: "the session is suspended",
		}
		cmd := &DiffCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}, Live: true}
		Expect(cmd.run(context.Background(), out, errOut)).To(Succeed())
		Expect(fake.diffReqs).To(HaveLen(1))
		Expect(fake.diffReqs[0].Source).To(Equal(v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE))
		Expect(out.String()).To(Equal("diff --git a/a.go b/a.go\n+x\n"))
		Expect(errOut.String()).To(ContainSubstring("Showing the last checkpoint: the session is suspended."))
	})

	It("asks for the checkpoint without --live", func() {
		fake.diff = &v1.GetSessionDiffResponse{}
		cmd := &DiffCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}}
		Expect(cmd.run(context.Background(), out, errOut)).To(Succeed())
		Expect(fake.diffReqs[0].Source).To(Equal(v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT))
		Expect(errOut.String()).To(ContainSubstring("No changes."))
	})

	It("prints each diff of --follow until the session ends", func() {
		fake.watched = []*v1.GetSessionDiffResponse{
			{Diff: "first\n", ChangedPaths: []string{"a"}, Source: v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE, Revision: "0123456789abcdef"},
			{Diff: "second\n", ChangedPaths: []string{"a", "b"}, Source: v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT, Revision: "fedcba9876543210"},
		}
		cmd := &DiffCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}, Follow: true}
		Expect(cmd.run(context.Background(), out, errOut)).To(Succeed())
		Expect(out.String()).To(Equal("first\nsecond\n"))
		Expect(errOut.String()).To(ContainSubstring("== live workspace, revision 0123456789ab =="))
		Expect(errOut.String()).To(ContainSubstring("== last checkpoint, revision fedcba987654 =="))
		Expect(errOut.String()).To(ContainSubstring("The session has ended."))
	})

	It("prints a file, or its base version with --base", func() {
		fake.file = &v1.GetSessionFileResponse{
			Path: "a.go",
			File: &v1.SessionFile{Exists: true, Mode: v1.FileMode_FILE_MODE_REGULAR, Content: []byte("new"), Size: 10, Truncated: true},
			Base: &v1.SessionFile{Exists: true, Mode: v1.FileMode_FILE_MODE_REGULAR, Content: []byte("old"), Size: 3},
		}
		cmd := &FileCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}, Path: "a.go", Live: true}
		Expect(cmd.run(context.Background(), out, errOut)).To(Succeed())
		Expect(out.String()).To(Equal("new"))
		Expect(errOut.String()).To(ContainSubstring("cut short; it has 10 bytes"))
		Expect(fake.fileReqs[0].Source).To(Equal(v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE))
		Expect(fake.fileReqs[0].IncludeBase).To(BeFalse())

		out.Reset()
		cmd = &FileCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}, Path: "a.go", Base: true}
		Expect(cmd.run(context.Background(), out, errOut)).To(Succeed())
		Expect(out.String()).To(Equal("old"))
		Expect(fake.fileReqs[1].IncludeBase).To(BeTrue())
	})

	It("fails for a file that does not exist", func() {
		fake.file = &v1.GetSessionFileResponse{Path: "gone.go", File: &v1.SessionFile{}}
		cmd := &FileCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}, Path: "gone.go"}
		Expect(cmd.run(context.Background(), out, errOut)).To(MatchError(ContainSubstring("gone.go does not exist in the last checkpoint")))
	})
})
