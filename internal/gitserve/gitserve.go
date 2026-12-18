// Package gitserve serves one repository of the host to a guest over the
// git smart HTTP protocol, read only.
//
// The guest uses it as its "origin": `git fetch origin` in a chat reaches
// this handler on the gateway address of the VM. Each fetch first calls
// Options.Refresh, so the host can get the newest branches from the forge
// before git tells the guest what the refs are. The handler serves only
// upload-pack (fetch and clone). A push is refused, because the host is the
// only part that pushes: it takes the guest's commits out as a bundle, checks
// them and delivers them when the user submits.
//
// The handler runs `git upload-pack --stateless-rpc` for each request, as
// git-http-backend does, but without CGI. The dumb HTTP protocol is not
// served, because it reads files of the repository directly and would ignore
// the namespace.
//
// The namespace hides refs, not objects. In protocol v2, upload-pack sends
// any object of the repository whose id the client names, also when no
// advertised ref reaches it. Thus serve only a repository whose objects the
// guest may read.
package gitserve

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

// DefaultMaxRequestBytes is the largest request body that the handler
// accepts when Options.MaxRequestBytes is zero. A fetch request holds the
// wanted and the known commits ("want" and "have" lines of about 50 bytes),
// so a real request stays far below it.
const DefaultMaxRequestBytes = 32 << 20

// DefaultMaxConcurrent is the number of upload-pack processes that a handler
// runs at the same time when Options.MaxConcurrent is zero. A guest has one
// repository and fetches from it one time at a time, so two are sufficient,
// and the limit keeps a guest from starting many pack processes on the host.
const DefaultMaxConcurrent = 2

// bodyReadTimeout is how long a guest has to send the body of one fetch
// request. A request body is at most MaxRequestBytes and crosses a local link,
// so an honest client needs far less.
const bodyReadTimeout = 60 * time.Second

// Options configures a handler.
type Options struct {
	// RepoDir is the repository whose objects are served.
	RepoDir string
	// Namespace is the GIT_NAMESPACE of upload-pack: only the refs under
	// refs/namespaces/<Namespace>/ are advertised, without that prefix. An
	// empty Namespace serves every ref.
	Namespace string
	// Refresh runs before each ref advertisement. An error stops the request
	// and git shows a message to the user of the client. The message is the
	// one of a PublicError in the chain; any other error gets a general
	// message, because an error from the forge can hold a URL or other text
	// that the guest must not see.
	Refresh func(ctx context.Context) error
	// Log receives a line for each failed request. Nil uses slog.Default.
	Log *slog.Logger
	// MaxRequestBytes is the largest request body, after decompression.
	// Zero uses DefaultMaxRequestBytes.
	MaxRequestBytes int64
	// MaxConcurrent is the largest number of upload-pack processes that run
	// at the same time. A request over it waits for a free place until its
	// context ends. Zero uses DefaultMaxConcurrent.
	MaxConcurrent int
}

// PublicError is a Refresh error whose Message the guest can see.
type PublicError struct {
	Message string
	Err     error
}

func (e *PublicError) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e *PublicError) Unwrap() error { return e.Err }

const (
	refreshFailedMessage = "kvarn could not get the newest branches from the forge. Try again later."
	pushRefusedMessage   = "kvarn: pushing is not possible from this workspace, and it is not necessary. " +
		"Commit your work. The host takes your commits, and the user submits them."
	dumbRefusedMessage = "kvarn: this server supports only the smart HTTP protocol of git."
	busyMessage        = "kvarn: the server is busy. Try again later."
)

// NewHandler serves read-only smart HTTP (upload-pack only). receive-pack is
// refused with a clear message. The handler accepts any URL prefix: it looks
// only at the end of the path ("/info/refs", "/git-upload-pack").
func NewHandler(opts Options) http.Handler {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.MaxRequestBytes <= 0 {
		opts.MaxRequestBytes = DefaultMaxRequestBytes
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = DefaultMaxConcurrent
	}
	return &handler{opts: opts, slots: make(chan struct{}, opts.MaxConcurrent)}
}

type handler struct {
	opts Options
	// slots holds one value for each upload-pack process that runs.
	slots chan struct{}
}

// acquire waits for a free place to run upload-pack. It returns false when
// ctx ends first. A true result must be followed by a call to release.
func (h *handler) acquire(ctx context.Context) bool {
	select {
	case h.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *handler) release() { <-h.slots }

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/info/refs"):
		if r.Method != http.MethodGet {
			textError(w, http.StatusMethodNotAllowed, "kvarn: method not allowed")
			return
		}
		switch r.URL.Query().Get("service") {
		case "git-upload-pack":
			h.advertise(w, r)
		case "git-receive-pack":
			textError(w, http.StatusForbidden, pushRefusedMessage)
		case "":
			textError(w, http.StatusForbidden, dumbRefusedMessage)
		default:
			textError(w, http.StatusForbidden, "kvarn: unknown git service")
		}
	case strings.HasSuffix(path, "/git-upload-pack"):
		if r.Method != http.MethodPost {
			textError(w, http.StatusMethodNotAllowed, "kvarn: method not allowed")
			return
		}
		h.uploadPack(w, r)
	case strings.HasSuffix(path, "/git-receive-pack"):
		textError(w, http.StatusForbidden, pushRefusedMessage)
	case strings.HasSuffix(path, "/HEAD") || strings.Contains(path, "/objects/"):
		textError(w, http.StatusForbidden, dumbRefusedMessage)
	default:
		textError(w, http.StatusNotFound, "kvarn: not found")
	}
}

// advertise answers GET info/refs?service=git-upload-pack.
//
// Refresh runs here and nowhere else. Every git client starts a smart HTTP
// session with this request, in protocol v0 and in v2, so each fetch,
// clone or ls-remote refreshes once. In v0 this response holds the refs. In
// v2 it holds only the capabilities, and the refs come in the "ls-refs"
// POST that follows in the same session, which thus also sees the refreshed
// refs. A refresh on that POST too would only make each fetch wait twice.
// Also, git shows the text of a failed response to this request to the user
// ("remote: ..."), but not the text of a failed POST.
func (h *handler) advertise(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if h.opts.Refresh != nil {
		if err := h.opts.Refresh(ctx); err != nil {
			h.opts.Log.Warn("refresh before git ref advertisement failed", "error", err)
			msg := refreshFailedMessage
			var pub *PublicError
			if errors.As(err, &pub) && pub.Message != "" {
				msg = pub.Message
			}
			textError(w, http.StatusBadGateway, msg)
			return
		}
	}

	if !h.acquire(ctx) {
		textError(w, http.StatusServiceUnavailable, busyMessage)
		return
	}
	defer h.release()

	protocol := gitProtocol(r)
	var out bytes.Buffer
	// The advertisement is small, so it is held whole. Thus a failure of git
	// gets an error status and not a cut response.
	if _, err := scmgit.Run(ctx, h.cmd(protocol, []string{"--stateless-rpc", "--advertise-refs"}, nil, &out)); err != nil {
		h.opts.Log.Warn("git ref advertisement failed", "error", err)
		textError(w, http.StatusInternalServerError, "kvarn: the server could not list the refs")
		return
	}

	hdr := w.Header()
	noCache(hdr)
	hdr.Set("Content-Type", "application/x-git-upload-pack-advertisement")
	w.WriteHeader(http.StatusOK)
	// git-http-backend sends this service line only for protocol v0 and v1;
	// a v2 client reads the capability advertisement directly.
	if !isProtocolV2(protocol) {
		_, _ = io.WriteString(w, "001e# service=git-upload-pack\n0000")
	}
	_, _ = w.Write(out.Bytes())
}

// uploadPack answers POST git-upload-pack: the negotiation and the pack in
// v0, and each command (ls-refs, fetch) in v2.
func (h *handler) uploadPack(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); ct != "application/x-git-upload-pack-request" {
		textError(w, http.StatusUnsupportedMediaType, "kvarn: unexpected content type")
		return
	}
	ctx := r.Context()
	if !h.acquire(ctx) {
		textError(w, http.StatusServiceUnavailable, busyMessage)
		return
	}
	defer h.release()

	// The body streams to git while this request holds one of the few
	// slots, so a guest that sends its body slowly would keep that slot for
	// as long as it likes. A deadline on the read gives the slot back. The
	// error is ignored: a connection without deadlines keeps the context as
	// its only limit.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))

	body, err := h.openBody(w, r)
	if err != nil {
		h.bodyError(w, err)
		return
	}
	defer body.Close()

	hdr := w.Header()
	noCache(hdr)
	hdr.Set("Content-Type", "application/x-git-upload-pack-result")
	out := &responseWriter{w: w}
	// The body goes to git while git runs, so the host never holds a whole
	// request. The request context stops git when the client goes away.
	_, err = scmgit.Run(ctx, h.cmd(gitProtocol(r), []string{"--stateless-rpc"}, body, out))
	if out.started {
		if err != nil && ctx.Err() == nil {
			h.opts.Log.Warn("git upload-pack failed", "error", err)
		}
		return
	}
	// git can stop before it reads the whole body, for example at a
	// protocol error. The rest of the body is read here, up to the limit,
	// so that a body over the limit always gets the same answer.
	_, _ = io.Copy(io.Discard, body)
	if body.err != nil {
		h.bodyError(w, body.err)
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			h.opts.Log.Warn("git upload-pack failed", "error", err)
		}
		textError(w, http.StatusInternalServerError, "kvarn: the server could not send the objects")
	}
}

// bodyError answers a request whose body could not be read.
func (h *handler) bodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		textError(w, http.StatusRequestEntityTooLarge, "kvarn: the request is too large")
		return
	}
	h.opts.Log.Warn("read git request failed", "error", err)
	textError(w, http.StatusBadRequest, "kvarn: the request could not be read")
}

// requestBody is the request body as git reads it. It records the first
// read error other than io.EOF, because the command that reads it does not
// pass that error on when git stops first.
type requestBody struct {
	r     io.Reader
	close func() error
	err   error
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && b.err == nil {
		b.err = err
	}
	return n, err
}

func (b *requestBody) Close() error { return b.close() }

// openBody opens the request body, gzip or plain, with the limit. git sends
// a large request with Content-Encoding: gzip. The limit applies after
// decompression too, so a small compressed body cannot expand without end.
func (h *handler) openBody(w http.ResponseWriter, r *http.Request) (*requestBody, error) {
	limit := h.opts.MaxRequestBytes
	raw := http.MaxBytesReader(w, r.Body, limit)
	switch enc := r.Header.Get("Content-Encoding"); enc {
	case "", "identity":
		return &requestBody{r: raw, close: raw.Close}, nil
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(raw)
		if err != nil {
			return nil, err
		}
		return &requestBody{r: http.MaxBytesReader(w, gz, limit), close: gz.Close}, nil
	default:
		return nil, fmt.Errorf("content encoding %q is not supported", enc)
	}
}

// cmd builds the upload-pack command line.
func (h *handler) cmd(protocol string, flags []string, in io.Reader, out io.Writer) scmgit.Cmd {
	return scmgit.Cmd{
		// In protocol v0 a client can then ask only for objects that the
		// advertised refs reach, whatever the configuration of the
		// repository says.
		//
		// One thread per pack keeps the CPU that one guest can use on the
		// host small; the number of processes is limited by the handler.
		Config: []string{
			"uploadpack.allowTipSHA1InWant=false",
			"uploadpack.allowReachableSHA1InWant=false",
			"uploadpack.allowAnySHA1InWant=false",
			"pack.threads=1",
		},
		// Both are always set, so that a value in the environment of the
		// host process cannot change what the guest sees.
		Env: []string{
			"GIT_PROTOCOL=" + protocol,
			"GIT_NAMESPACE=" + h.opts.Namespace,
		},
		Sub:      "upload-pack",
		Flags:    flags,
		Operands: []string{h.opts.RepoDir},
		Input:    in,
		Stdout:   out,
	}
}

// gitProtocolRe matches the values of the Git-Protocol header that git
// sends ("version=2", keys and values joined by ":"). Other values are not
// passed on, because they go into the environment of a host process.
var gitProtocolRe = regexp.MustCompile(`^[A-Za-z0-9=:._-]{1,256}$`)

func gitProtocol(r *http.Request) string {
	v := r.Header.Get("Git-Protocol")
	if !gitProtocolRe.MatchString(v) {
		return ""
	}
	return v
}

func isProtocolV2(protocol string) bool {
	for _, kv := range strings.Split(protocol, ":") {
		if kv == "version=2" {
			return true
		}
	}
	return false
}

// textError sends a text/plain error. git prints the body of a failed
// info/refs response to the user, one "remote: " line per line, only when
// the type is text/plain.
func textError(w http.ResponseWriter, status int, msg string) {
	hdr := w.Header()
	noCache(hdr)
	hdr.Set("Content-Type", "text/plain; charset=utf-8")
	hdr.Del("Content-Encoding")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

// noCache sets the headers that git-http-backend sets, so that no proxy
// keeps a ref list or a pack.
func noCache(hdr http.Header) {
	hdr.Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	hdr.Set("Pragma", "no-cache")
	hdr.Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

// responseWriter sends each write of git to the client at once, so that
// progress lines arrive while the pack is made. It records whether the
// response started, because after that an error status is not possible.
type responseWriter struct {
	w       http.ResponseWriter
	started bool
}

func (rw *responseWriter) Write(p []byte) (int, error) {
	rw.started = true
	n, err := rw.w.Write(p)
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}
