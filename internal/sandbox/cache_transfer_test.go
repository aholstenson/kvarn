package sandbox_test

import (
	"bytes"
	"context"
	"io"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/sandbox/cache"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// streamMockProxy extends mockRunnerProxy with StreamToGuest/StreamFromGuest tracking.
type streamMockProxy struct {
	mockRunnerProxy

	streamToGuestCalls []streamToGuestCall
	streamToGuestErr   error

	streamFromGuestCalls []streamFromGuestCall
	streamFromGuestData  []byte
	streamFromGuestErr   error
}

type streamToGuestCall struct {
	DestPath string
	Data     []byte
	Size     int64
}

type streamFromGuestCall struct {
	SrcPath string
}

func newStreamMockRunner() *streamMockProxy {
	return &streamMockProxy{
		mockRunnerProxy: mockRunnerProxy{
			responses:     make(map[string]*v1.SessionExecResponse),
			execResponses: make(map[string]*v1.ExecResponse),
			errors:        make(map[string]error),
		},
	}
}

func (m *streamMockProxy) StreamToGuest(_ context.Context, destPath string, src io.Reader, size int64) error {
	if m.streamToGuestErr != nil {
		return m.streamToGuestErr
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	m.streamToGuestCalls = append(m.streamToGuestCalls, streamToGuestCall{
		DestPath: destPath,
		Data:     data,
		Size:     size,
	})
	return nil
}

func (m *streamMockProxy) StreamFromGuest(_ context.Context, srcPath string, dest io.Writer) error {
	m.streamFromGuestCalls = append(m.streamFromGuestCalls, streamFromGuestCall{SrcPath: srcPath})
	if m.streamFromGuestErr != nil {
		return m.streamFromGuestErr
	}
	if m.streamFromGuestData != nil {
		_, err := dest.Write(m.streamFromGuestData)
		return err
	}
	return nil
}

// mockCacheProvider is an in-memory cache.Provider for transfer tests.
type mockCacheProvider struct {
	restoreData map[string][]byte // keyStr -> exact-hit tar bytes
	warm        map[string]bool   // keyStr -> serve as warm start
	hasKeys     map[string]bool   // keyStr -> Has() == true
	saved       map[string][]byte // keyStr -> bytes received by Save
}

func newMockCacheProvider() *mockCacheProvider {
	return &mockCacheProvider{
		restoreData: make(map[string][]byte),
		warm:        make(map[string]bool),
		hasKeys:     make(map[string]bool),
		saved:       make(map[string][]byte),
	}
}

func keyStr(k cache.Key) string { return k.Bucket + "|" + k.InputKey }

func (p *mockCacheProvider) Restore(k cache.Key) (*cache.RestoreResult, error) {
	d, ok := p.restoreData[keyStr(k)]
	if !ok {
		return nil, nil
	}
	return &cache.RestoreResult{
		Reader:   io.NopCloser(bytes.NewReader(d)),
		Warm:     p.warm[keyStr(k)],
		InputKey: k.InputKey,
	}, nil
}

func (p *mockCacheProvider) Save(k cache.Key, data io.Reader) error {
	b, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	p.saved[keyStr(k)] = b
	return nil
}

func (p *mockCacheProvider) Has(k cache.Key) (bool, error) { return p.hasKeys[keyStr(k)], nil }
func (p *mockCacheProvider) List(string) ([]cache.Entry, error) {
	return nil, nil
}
func (p *mockCacheProvider) Clear(string) error { return nil }
func (p *mockCacheProvider) Evict(cache.Quota) (cache.EvictReport, error) {
	return cache.EvictReport{}, nil
}

var _ cache.Provider = (*mockCacheProvider)(nil)

func layerFor(bucket, inputKey, guestPath string) cache.Layer {
	return cache.Layer{
		Key:       cache.Key{ProjectID: "proj-1", Bucket: bucket, InputKey: inputKey, GuestPath: guestPath},
		GuestPath: guestPath,
	}
}

var _ = Describe("RestoreCache", func() {
	var (
		runner   *streamMockProxy
		provider *mockCacheProvider
		ctx      context.Context
	)

	BeforeEach(func() {
		runner = newStreamMockRunner()
		provider = newMockCacheProvider()
		ctx = context.Background()
	})

	It("streams an exact-hit tarball to guest and extracts it", func() {
		l := layerFor("go", "aaaa", "/home/kvarn/go")
		provider.restoreData[keyStr(l.Key)] = []byte("tar-bytes")

		err := sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{l}, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(runner.streamToGuestCalls).To(HaveLen(1))
		Expect(string(runner.streamToGuestCalls[0].Data)).To(Equal("tar-bytes"))

		extractCalls := filterExecByCommand(runner.execCalls, "sh")
		Expect(extractCalls).To(HaveLen(1))
		Expect(extractCalls[0].Args[1]).To(ContainSubstring(`runuser -u kvarn -- tar -C "$target"`))
		Expect(extractCalls[0].Args[3:]).To(Equal([]string{
			runner.streamToGuestCalls[0].DestPath, "/home/kvarn/go",
		}))
	})

	It("passes a cache path to the root shell as an argument, never as script text", func() {
		l := layerFor("user:x", "aaaa", "/home/kvarn/a b; touch /pwned")
		provider.restoreData[keyStr(l.Key)] = []byte("tar-bytes")

		Expect(sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{l}, nil)).To(Succeed())

		extractCalls := filterExecByCommand(runner.execCalls, "sh")
		Expect(extractCalls).To(HaveLen(1))
		Expect(extractCalls[0].Args[1]).NotTo(ContainSubstring("pwned"))
		Expect(extractCalls[0].Args).To(ContainElement("/home/kvarn/a b; touch /pwned"))
	})

	It("stages the tarball in a directory that only root can write", func() {
		l := layerFor("go", "aaaa", "/home/kvarn/go")
		provider.restoreData[keyStr(l.Key)] = []byte("tar-bytes")

		Expect(sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{l}, nil)).To(Succeed())

		installs := filterExecByCommand(runner.execCalls, "install")
		Expect(installs).To(HaveLen(1))
		Expect(installs[0].Args).To(Equal([]string{"-d", "-m", "0700", "/var/lib/kvarn-cache"}))
		Expect(runner.streamToGuestCalls).To(HaveLen(1))
		Expect(runner.streamToGuestCalls[0].DestPath).To(HavePrefix("/var/lib/kvarn-cache/"))
	})

	It("does not stream a tarball when the staging directory cannot be made", func() {
		l := layerFor("go", "aaaa", "/home/kvarn/go")
		provider.restoreData[keyStr(l.Key)] = []byte("tar-bytes")
		runner.execResponses["install -d -m 0700 /var/lib/kvarn-cache"] = &v1.ExecResponse{ExitCode: 1, Stderr: "denied"}

		Expect(sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{l}, nil)).To(Succeed())
		Expect(runner.streamToGuestCalls).To(BeEmpty())
	})

	It("still restores a warm-start tarball", func() {
		l := layerFor("go", "wanted", "/home/kvarn/go")
		provider.restoreData[keyStr(l.Key)] = []byte("warm-bytes")
		provider.warm[keyStr(l.Key)] = true

		err := sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{l}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.streamToGuestCalls).To(HaveLen(1))
		Expect(string(runner.streamToGuestCalls[0].Data)).To(Equal("warm-bytes"))
	})

	It("does not restore into a path outside the kvarn home", func() {
		for _, p := range []string{"/etc", "/", "/home/kvarn", "/home/kvarn/../../etc", "relative"} {
			l := layerFor("user:x", "aaaa", p)
			provider.restoreData[keyStr(l.Key)] = []byte("tar-bytes")

			Expect(sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{l}, nil)).To(Succeed())
		}
		Expect(runner.streamToGuestCalls).To(BeEmpty())
		Expect(filterExecByCommand(runner.execCalls, "sh")).To(BeEmpty())
	})

	It("names each skipped path and the reason when the restore ends", func() {
		refused := layerFor("user:etc", "aaaa", "/etc")
		failed := layerFor("go", "bbbb", "/home/kvarn/go")
		missed := layerFor("npm", "cccc", "/home/kvarn/.npm")
		provider.restoreData[keyStr(refused.Key)] = []byte("tar-bytes")
		provider.restoreData[keyStr(failed.Key)] = []byte("tar-bytes")
		runner.execResponses["install -d -m 0700 /var/lib/kvarn-cache"] = &v1.ExecResponse{ExitCode: 1, Stderr: "denied"}

		var events []sandbox.Event
		Expect(sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{refused, failed, missed},
			func(e sandbox.Event) { events = append(events, e) })).To(Succeed())

		Expect(events).NotTo(BeEmpty())
		done, ok := events[len(events)-1].(sandbox.CacheRestoredEvent)
		Expect(ok).To(BeTrue())
		Expect(done.Skipped).To(HaveLen(2))
		Expect(done.Skipped[0].Path).To(Equal("/etc"))
		Expect(done.Skipped[0].Reason).To(ContainSubstring("must be inside /home/kvarn"))
		Expect(done.Skipped[1].Path).To(Equal("/home/kvarn/go"))
		Expect(done.Skipped[1].Reason).To(ContainSubstring("denied"))
	})

	It("skips on a miss", func() {
		l := layerFor("go", "aaaa", "/home/kvarn/go")
		err := sandbox.RestoreCache(ctx, runner, provider, []cache.Layer{l}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.streamToGuestCalls).To(BeEmpty())
	})
})

var _ = Describe("SaveCache", func() {
	var (
		runner   *streamMockProxy
		provider *mockCacheProvider
		ctx      context.Context
	)

	BeforeEach(func() {
		runner = newStreamMockRunner()
		provider = newMockCacheProvider()
		ctx = context.Background()
	})

	It("streams a tarball from guest to the provider", func() {
		l := layerFor("go", "aaaa", "/home/kvarn/go")
		runner.streamFromGuestData = []byte("saved-tar")

		err := sandbox.SaveCache(ctx, runner, provider, []cache.Layer{l}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.streamFromGuestCalls).To(HaveLen(1))
		Expect(provider.saved[keyStr(l.Key)]).To(Equal([]byte("saved-tar")))
	})

	It("archives into a directory that only root can write", func() {
		l := layerFor("go", "aaaa", "/home/kvarn/go")
		runner.streamFromGuestData = []byte("saved-tar")

		Expect(sandbox.SaveCache(ctx, runner, provider, []cache.Layer{l}, nil)).To(Succeed())

		installs := filterExecByCommand(runner.execCalls, "install")
		Expect(installs).To(HaveLen(1))
		Expect(installs[0].Args).To(Equal([]string{"-d", "-m", "0700", "/var/lib/kvarn-cache"}))
		tars := filterExecByCommand(runner.execCalls, "sh")
		Expect(tars).To(HaveLen(1))
		Expect(tars[0].Args[3]).To(Equal("/home/kvarn/go"))
		Expect(tars[0].Args[4]).To(HavePrefix("/var/lib/kvarn-cache/"))
		Expect(runner.streamFromGuestCalls).To(HaveLen(1))
		Expect(runner.streamFromGuestCalls[0].SrcPath).To(HavePrefix("/var/lib/kvarn-cache/"))
	})

	It("skips the guest-side tar entirely when the layer is already present", func() {
		l := layerFor("go", "aaaa", "/home/kvarn/go")
		provider.hasKeys[keyStr(l.Key)] = true

		err := sandbox.SaveCache(ctx, runner, provider, []cache.Layer{l}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.streamFromGuestCalls).To(BeEmpty())
		Expect(filterExecByCommand(runner.execCalls, "sh")).To(BeEmpty())
		Expect(provider.saved).To(BeEmpty())
	})

	It("does not archive a path outside the kvarn home", func() {
		l := layerFor("user:etc", "aaaa", "/etc")
		runner.streamFromGuestData = []byte("saved-tar")

		err := sandbox.SaveCache(ctx, runner, provider, []cache.Layer{l}, nil)
		Expect(err).To(MatchError(ContainSubstring("must be inside /home/kvarn")))
		Expect(runner.execCalls).To(BeEmpty())
		Expect(provider.saved).To(BeEmpty())
	})

	It("skips non-existent cache directories", func() {
		l := layerFor("npm", "aaaa", "/home/kvarn/.npm")
		runner.execResponses["test -d /home/kvarn/.npm"] = &v1.ExecResponse{ExitCode: 1}

		err := sandbox.SaveCache(ctx, runner, provider, []cache.Layer{l}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.streamFromGuestCalls).To(BeEmpty())
	})
})

// filterExecByCommand returns exec calls matching the given command name.
func filterExecByCommand(calls []execCall, command string) []execCall {
	var out []execCall
	for _, c := range calls {
		if c.Command == command {
			out = append(out, c)
		}
	}
	return out
}

// Verify the mock satisfies the interface.
var _ sandbox.RunnerProxy = (*streamMockProxy)(nil)
