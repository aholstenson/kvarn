package preview_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/preview/snapshot"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// guestStub answers the scripts a capture and a restore run, recording what
// crossed it so a spec can assert on the order as well as the content.
type guestStub struct {
	mu sync.Mutex
	// events is everything that happened, in order.
	events []string
	// scripts are the privileged commands, each with its arguments joined.
	scripts []string
	// requests are the privileged commands. A script that runs in a mount
	// namespace of its own is recorded as the "sh" call inside unshare.
	requests []*v1.ExecRequest
	// guarded are the scripts that ran in a mount namespace of their own.
	guarded []string
	// shell are the commands run in the boot's shell session.
	shell []string

	// hasState decides what the state probe answers.
	hasState bool
	// nothingToTar makes the archiving script report an empty guest.
	nothingToTar bool
	// tarExit, when non-zero, fails the archiving script.
	tarExit int32
	// shellExit, when non-zero, fails every shell command.
	shellExit int32

	// archive is what the guest hands back when its archive is streamed out.
	archive []byte
	// received is what was streamed into the guest.
	received []byte
	// streamedTo and streamedFrom are the guest paths of the streams.
	streamedTo   []string
	streamedFrom []string
	// installExit, when non-zero, fails the staging directory.
	installExit int32
	// stopped are the process IDs StopProcess was asked for.
	stopped []string
}

func newGuestStub() *guestStub {
	return &guestStub{archive: []byte("tarball")}
}

func (g *guestStub) note(event string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.events = append(g.events, event)
}

// unshareSh is how the state scripts that change files reach the guest:
// unshare runs the "sh" call in a private mount namespace.
var unshareSh = []string{"--mount", "--propagation", "private", "--", "sh"}

func (g *guestStub) Exec(_ context.Context, req *v1.ExecRequest) (*v1.ExecResponse, error) {
	guarded := false
	if req.Command == "unshare" {
		Expect(req.Args[:len(unshareSh)]).To(Equal(unshareSh))
		req = &v1.ExecRequest{Command: "sh", Args: req.Args[len(unshareSh):], Privileged: req.Privileged}
		guarded = true
	}
	script := strings.Join(req.Args, " ")
	g.mu.Lock()
	g.scripts = append(g.scripts, script)
	g.requests = append(g.requests, req)
	if guarded {
		g.guarded = append(g.guarded, req.Args[1])
	}
	g.mu.Unlock()

	switch {
	case req.Command == "rm":
		g.note("cleanup")
		return &v1.ExecResponse{}, nil
	case req.Command == "install":
		g.note("install")
		return &v1.ExecResponse{ExitCode: g.installExit, Stderr: "denied"}, nil
	case strings.Contains(script, "ls -A"):
		g.note("probe")
		if g.hasState {
			return &v1.ExecResponse{}, nil
		}
		return &v1.ExecResponse{ExitCode: 1}, nil
	case strings.Contains(script, "--zstd -cf"):
		g.note("tar")
		if g.nothingToTar {
			return &v1.ExecResponse{ExitCode: 3}, nil
		}
		return &v1.ExecResponse{ExitCode: g.tarExit, Stderr: "tar: no space left"}, nil
	case strings.Contains(script, " -xf "):
		g.note("untar")
		return &v1.ExecResponse{}, nil
	case strings.Contains(script, "chown -h kvarn:kvarn"):
		g.note("prepare")
		return &v1.ExecResponse{}, nil
	default:
		g.note("sh")
		return &v1.ExecResponse{}, nil
	}
}

func (g *guestStub) SessionExec(_ context.Context, req *v1.SessionExecRequest, _ sandbox.OutputCallback) (*v1.SessionExecResponse, error) {
	g.mu.Lock()
	g.shell = append(g.shell, req.Command)
	g.mu.Unlock()
	g.note("shell:" + req.Command)
	return &v1.SessionExecResponse{ExitCode: g.shellExit, Stderr: "hook failed"}, nil
}

func (g *guestStub) StreamToGuest(_ context.Context, dest string, src io.Reader, _ int64) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	g.mu.Lock()
	g.received = data
	g.streamedTo = append(g.streamedTo, dest)
	g.mu.Unlock()
	g.note("stream-in")
	return nil
}

func (g *guestStub) StreamFromGuest(_ context.Context, src string, dest io.Writer) error {
	g.mu.Lock()
	g.streamedFrom = append(g.streamedFrom, src)
	g.mu.Unlock()
	g.note("stream-out")
	_, err := io.Copy(dest, bytes.NewReader(g.archive))
	return err
}

func (g *guestStub) StartProcess(context.Context, *v1.StartProcessRequest, sandbox.OutputCallback, sandbox.ProcessExitCallback) (*v1.StartProcessResponse, error) {
	return nil, errors.ErrUnsupported
}

func (g *guestStub) StopProcess(_ context.Context, req *v1.StopProcessRequest) (*v1.StopProcessResponse, error) {
	g.mu.Lock()
	g.stopped = append(g.stopped, req.ProcessId)
	g.mu.Unlock()
	g.note("stop:" + req.ProcessId)
	return &v1.StopProcessResponse{}, nil
}

func (g *guestStub) ListProcesses(context.Context, *v1.ListProcessesRequest) (*v1.ListProcessesResponse, error) {
	return nil, errors.ErrUnsupported
}

func (g *guestStub) CreateSession(context.Context, *v1.CreateSessionRequest) (*v1.CreateSessionResponse, error) {
	return nil, errors.ErrUnsupported
}
func (g *guestStub) CloseSession(context.Context, *v1.CloseSessionRequest) (*v1.CloseSessionResponse, error) {
	return nil, errors.ErrUnsupported
}
func (g *guestStub) UploadFiles(context.Context, *v1.UploadFilesRequest) (*v1.UploadFilesResponse, error) {
	return nil, errors.ErrUnsupported
}
func (g *guestStub) ReadFile(context.Context, *v1.ReadFileRequest) (*v1.ReadFileResponse, error) {
	return nil, errors.ErrUnsupported
}
func (g *guestStub) EditFile(context.Context, *v1.EditFileRequest) (*v1.EditFileResponse, error) {
	return nil, errors.ErrUnsupported
}
func (g *guestStub) WriteFile(context.Context, *v1.WriteFileRequest) (*v1.WriteFileResponse, error) {
	return nil, errors.ErrUnsupported
}

func (g *guestStub) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string{}, g.events...)
}

// call returns the privileged shell call whose script contains marker.
func (g *guestStub) call(marker string) *v1.ExecRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, req := range g.requests {
		if req.Command == "sh" && len(req.Args) > 1 && strings.Contains(req.Args[1], marker) {
			return req
		}
	}
	return nil
}

// scriptTexts returns the script text of every privileged shell call, without
// the arguments.
func (g *guestStub) scriptTexts() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, req := range g.requests {
		if req.Command == "sh" && len(req.Args) > 1 {
			out = append(out, req.Args[1])
		}
	}
	return strings.Join(out, "\n---\n")
}

func (g *guestStub) allScripts() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.scripts, "\n---\n")
}

// stateArchive builds a zstd-compressed tar archive with the given members, the
// way the guest's capture writes one. Regular files are empty.
func stateArchive(members ...tar.Header) []byte {
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	Expect(err).NotTo(HaveOccurred())
	tw := tar.NewWriter(enc)
	for _, m := range members {
		if m.Mode == 0 {
			m.Mode = 0o755
		}
		Expect(tw.WriteHeader(&m)).To(Succeed())
	}
	Expect(tw.Close()).To(Succeed())
	Expect(enc.Close()).To(Succeed())
	return buf.Bytes()
}

func dirMember(name string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeDir}
}

func fileMember(name string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeReg}
}

// nosymfollowHome is the first command of each state script that changes
// files as root.
const nosymfollowHome = "set -e\nmount --rbind -o nosymfollow=recursive /home/kvarn /home/kvarn\n"

// stagedArchive is where the state archive is kept in the guest.
const stagedArchive = "/var/lib/kvarn-preview-state/state.tar.zst"

var _ = Describe("Preview state", func() {
	var (
		ctx   context.Context
		guest *guestStub
		store *snapshot.FileStore
		id    snapshot.ID
	)

	BeforeEach(func() {
		ctx = context.Background()
		guest = newGuestStub()
		store = snapshot.NewFileStore(GinkgoT().TempDir())
		id = snapshot.ID{ProjectID: "proj", RefLabel: "main"}
	})

	Describe("PrepareStateDir", func() {
		It("creates the state directory and gives it to the kvarn user", func() {
			Expect(preview.PrepareStateDir(ctx, guest)).To(Succeed())
			call := guest.call("chown -h kvarn:kvarn")
			Expect(call).NotTo(BeNil())
			Expect(call.Privileged).To(BeTrue())
			Expect(call.Args[1]).To(ContainSubstring(`mkdir -p -- "$dir"`))
			Expect(call.Args[3:]).To(Equal([]string{"/home/kvarn/state"}))
			Expect(guest.guarded).To(ConsistOf(HavePrefix(nosymfollowHome)))
		})
	})

	Describe("HasState", func() {
		It("reports an empty state directory as nothing to keep", func() {
			has, err := preview.HasState(ctx, guest, project.PreviewState{})
			Expect(err).NotTo(HaveOccurred())
			Expect(has).To(BeFalse())
		})

		It("reports a state directory with something in it", func() {
			guest.hasState = true
			has, err := preview.HasState(ctx, guest, project.PreviewState{})
			Expect(err).NotTo(HaveOccurred())
			Expect(has).To(BeTrue())
		})

		It("also looks at the declared paths", func() {
			_, err := preview.HasState(ctx, guest, project.PreviewState{
				Paths: []string{"/home/kvarn/pgdata"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.call("ls -A").Args[3:]).To(Equal([]string{"/home/kvarn/state", "/home/kvarn/pgdata"}))
		})

		It("passes a declared path as an argument, never as script text", func() {
			_, err := preview.HasState(ctx, guest, project.PreviewState{
				Paths: []string{"/home/kvarn/a b; touch /pwned"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.scriptTexts()).NotTo(ContainSubstring("pwned"))
			Expect(guest.call("ls -A").Args).To(ContainElement("/home/kvarn/a b; touch /pwned"))
		})
	})

	Describe("StopServices", func() {
		var cfg *project.Config

		BeforeEach(func() {
			cfg = &project.Config{Preview: project.Preview{
				Sites: map[string]project.PreviewSite{"web": {Port: 3000}},
				Serve: []project.PreviewProcess{
					{Name: "database", Run: "postgres"},
					{Name: "web", Run: "npm start"},
				},
			}}
		})

		It("stops each serve step, last started first", func() {
			Expect(preview.StopServices(ctx, guest, cfg, "proj/main", 0)).To(Succeed())
			Expect(guest.stopped).To(Equal([]string{"proj/main/serve-1", "proj/main/serve-0"}))
		})

		It("has nothing to stop when the repository declares no serve steps", func() {
			bare := &project.Config{Preview: project.Preview{
				Sites: map[string]project.PreviewSite{"web": {Port: 3000}},
			}}
			Expect(preview.StopServices(ctx, guest, bare, "proj/main", 0)).To(Succeed())
			Expect(guest.stopped).To(BeEmpty())
		})

		It("has nothing to stop on a sandbox that supervises nothing", func() {
			Expect(preview.StopServices(ctx, nil, cfg, "proj/main", 0)).To(Succeed())
		})
	})

	Describe("Capture", func() {
		opts := func(guest *guestStub, store snapshot.Store, id snapshot.ID, st project.PreviewState) preview.CaptureOpts {
			return preview.CaptureOpts{
				Proxy: guest, Runner: guest, ShellSessionID: "shell",
				Store: store, ID: id, State: st,
			}
		}

		It("archives the state directory and stores it", func() {
			meta, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{}))
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.Bytes).To(Equal(int64(len("tarball"))))

			r, _, err := store.Open(id)
			Expect(err).NotTo(HaveOccurred())
			defer r.Close()
			body, err := io.ReadAll(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(body)).To(Equal("tarball"))
		})

		It("archives as root with symlinks below the kvarn home not followed", func() {
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.guarded).To(HaveLen(1))
			Expect(guest.guarded[0]).To(HavePrefix(nosymfollowHome))
			Expect(guest.guarded[0]).To(ContainSubstring("--zstd -cf"))
		})

		It("archives the declared paths alongside the state directory", func() {
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{
				Paths: []string{"/home/kvarn/pgdata"},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.call("-cf").Args[3:]).To(Equal([]string{
				stagedArchive, "/home/kvarn/state", "/home/kvarn/pgdata",
			}))
		})

		It("archives into a directory that only root can write", func() {
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{}))
			Expect(err).NotTo(HaveOccurred())

			installs := 0
			for _, req := range guest.requests {
				if req.Command == "install" {
					installs++
					Expect(req.Args).To(Equal([]string{"-d", "-m", "0700", "/var/lib/kvarn-preview-state"}))
				}
			}
			Expect(installs).To(Equal(1))
			Expect(guest.streamedFrom).To(Equal([]string{stagedArchive}))
		})

		It("does not archive when the staging directory cannot be made", func() {
			guest.installExit = 1
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("/var/lib/kvarn-preview-state")))
			Expect(guest.seen()).To(Equal([]string{"install"}))
		})

		It("passes a declared path as an argument, never as script text", func() {
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{
				Paths: []string{"/home/kvarn/a b; touch /pwned"},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.scriptTexts()).NotTo(ContainSubstring("pwned"))
			Expect(guest.call("-cf").Args).To(ContainElement("/home/kvarn/a b; touch /pwned"))
		})

		It("archives a path below another declared path only once", func() {
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{
				Paths: []string{"/home/kvarn/data/pg", "/home/kvarn/data"},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.call("-cf").Args[3:]).To(Equal([]string{
				stagedArchive, "/home/kvarn/state", "/home/kvarn/data",
			}))
		})

		DescribeTable("refuses a state path outside the kvarn home",
			func(p, wantErr string) {
				_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{
					Paths: []string{p},
				}))
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
				Expect(guest.seen()).To(BeEmpty())
			},
			Entry("the root directory", "/", "must be inside /home/kvarn"),
			Entry("a system directory", "/etc/systemd/system/x.service.d", "must be inside /home/kvarn"),
			Entry("a path that climbs out with ..", "/home/kvarn/../../etc", "must be inside /home/kvarn"),
			Entry("a relative path", "data", "must be absolute"),
			Entry("the home directory", "/home/kvarn", "is the home directory itself"),
		)

		It("runs the save hooks before anything is archived", func() {
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{
				Save: []project.Step{{Name: "Dump database", Run: "pg_dump > $KVARN_PREVIEW_STATE_DIR/app.dump"}},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.seen()).To(Equal([]string{
				"shell:pg_dump > $KVARN_PREVIEW_STATE_DIR/app.dump",
				"install", "tar", "stream-out", "cleanup",
			}))
		})

		It("stores nothing when a save hook fails", func() {
			guest.shellExit = 1
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{
				Save: []project.Step{{Name: "Dump database", Run: "pg_dump"}},
			}))
			Expect(err).To(MatchError(ContainSubstring(`state save step "Dump database"`)))

			_, _, err = store.Open(id)
			Expect(err).To(MatchError(snapshot.ErrNoSnapshot))
		})

		It("stores nothing when the guest holds none of the declared paths", func() {
			guest.nothingToTar = true
			meta, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{}))
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.CreatedAt.IsZero()).To(BeTrue())

			_, _, err = store.Open(id)
			Expect(err).To(MatchError(snapshot.ErrNoSnapshot))
		})

		It("reports a tar that failed rather than storing a partial archive", func() {
			guest.tarExit = 2
			_, err := preview.Capture(ctx, opts(guest, store, id, project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("archive preview state")))

			_, _, err = store.Open(id)
			Expect(err).To(MatchError(snapshot.ErrNoSnapshot))
		})

		It("refuses an archive over its cap and keeps the previous one", func() {
			Expect(store.Save(id, snapshot.Meta{}, strings.NewReader("older"))).To(Succeed())

			guest.archive = bytes.Repeat([]byte("x"), 4096)
			o := opts(guest, store, id, project.PreviewState{})
			o.MaxBytes = 16
			_, err := preview.Capture(ctx, o)
			Expect(err).To(MatchError(preview.ErrStateTooLarge))

			// The cap has to be enforced before the rename, or refusing the capture
			// would itself be what loses the data.
			r, _, err := store.Open(id)
			Expect(err).NotTo(HaveOccurred())
			defer r.Close()
			body, err := io.ReadAll(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(body)).To(Equal("older"))
		})

		It("records the commit and hostnames the archive came from", func() {
			o := opts(guest, store, id, project.PreviewState{})
			o.Meta = snapshot.Meta{Commit: "abc1234", Hosts: []string{"pr-9.preview.example.com"}, Ref: "feat/login"}
			_, err := preview.Capture(ctx, o)
			Expect(err).NotTo(HaveOccurred())

			meta, err := store.Stat(id)
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.Commit).To(Equal("abc1234"))
			Expect(meta.Hosts).To(ConsistOf("pr-9.preview.example.com"))
			Expect(meta.Ref).To(Equal("feat/login"))
		})
	})

	Describe("Restore", func() {
		var archive []byte

		BeforeEach(func() {
			archive = stateArchive(dirMember("home/kvarn/state/"), fileMember("home/kvarn/state/app.dump"))
		})

		opts := func(st project.PreviewState) preview.RestoreOpts {
			return preview.RestoreOpts{
				Proxy: guest, Runner: guest, ShellSessionID: "shell",
				Store: store, ID: id, State: st,
			}
		}

		It("reports nothing restored on the first boot of a preview", func() {
			restored, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).NotTo(HaveOccurred())
			Expect(restored).To(BeFalse())
			Expect(guest.seen()).To(BeEmpty())
		})

		It("streams the archive in, unpacks it, then runs the restore hooks", func() {
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			restored, err := preview.Restore(ctx, opts(project.PreviewState{
				Restore: []project.Step{{Name: "Load database", Run: "pg_restore app.dump"}},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(restored).To(BeTrue())
			Expect(guest.seen()).To(Equal([]string{
				"prepare", "install", "stream-in", "untar", "shell:pg_restore app.dump",
			}))
			Expect(guest.received).To(Equal(archive))
			Expect(guest.streamedTo).To(Equal([]string{stagedArchive}))
			Expect(guest.call(" -xf ").Args[3:]).To(Equal([]string{stagedArchive, "/home/kvarn/state"}))
			// Both root steps that change files run with symlinks below the
			// kvarn home not followed.
			Expect(guest.guarded).To(HaveLen(2))
			for _, script := range guest.guarded {
				Expect(script).To(HavePrefix(nosymfollowHome))
			}
		})

		It("does not run the restore hooks when there was nothing to restore", func() {
			restored, err := preview.Restore(ctx, opts(project.PreviewState{
				Restore: []project.Step{{Name: "Load database", Run: "pg_restore app.dump"}},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(restored).To(BeFalse())
			Expect(guest.shell).To(BeEmpty())
		})

		It("chowns every directory the privileged mkdir created", func() {
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{
				Paths: []string{"/home/kvarn/.local/share/containers/storage/volumes/pgdata"},
			}))
			Expect(err).NotTo(HaveOccurred())
			// Otherwise the ancestors stay root-owned and the preview's own writes
			// into them are denied.
			Expect(guest.call("chown -h kvarn:kvarn").Args[3:]).To(Equal([]string{
				"/home/kvarn/.local",
				"/home/kvarn/.local/share",
				"/home/kvarn/.local/share/containers",
				"/home/kvarn/.local/share/containers/storage",
				"/home/kvarn/.local/share/containers/storage/volumes",
				"/home/kvarn/.local/share/containers/storage/volumes/pgdata",
				"/home/kvarn/state",
			}))
		})

		It("refuses a state path outside the kvarn home before root acts on it", func() {
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{
				Paths: []string{"/etc/systemd/system/x.service.d"},
			}))
			Expect(err).To(MatchError(ContainSubstring("must be inside /home/kvarn")))
			Expect(guest.seen()).To(BeEmpty())
		})

		It("stamps the archive so restoring holds off the prune horizon", func() {
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			report, err := store.Prune(time.Nanosecond, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report.Removed).To(Equal(1), "the archive should have been old enough to sweep")

			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())
			_, err = preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).NotTo(HaveOccurred())

			report, err = store.Prune(time.Hour, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(report.Removed).To(BeZero())
		})

		It("does not stream the archive when the staging directory cannot be made", func() {
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())
			guest.installExit = 1

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("/var/lib/kvarn-preview-state")))
			Expect(guest.streamedTo).To(BeEmpty())
			Expect(guest.call(" -xf ")).To(BeNil())
		})

		It("passes a declared path as an argument, never as script text", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				dirMember("home/kvarn/a b; touch /pwned/"),
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{
				Paths: []string{"/home/kvarn/a b; touch /pwned"},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.scriptTexts()).NotTo(ContainSubstring("pwned"))
			Expect(guest.call(" -xf ").Args).To(ContainElement("/home/kvarn/a b; touch /pwned"))
		})

		It("unpacks only the paths that kvarn.yml declares now", func() {
			// The archive was captured when kvarn.yml also declared
			// /home/kvarn/workspace/data. That path can be a symlink to /etc in
			// the commit that boots now.
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				dirMember("home/kvarn/workspace/data/"),
				fileMember("home/kvarn/workspace/data/passwd"),
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{
				Paths: []string{"/home/kvarn/pgdata"},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.call(" -xf ").Args[3:]).To(Equal([]string{stagedArchive, "/home/kvarn/state"}))
		})

		It("refuses an archive with a hard link to a path outside the restored paths", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				tar.Header{Name: "home/kvarn/state/shadow", Typeflag: tar.TypeLink, Linkname: "etc/shadow"},
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("hard link")))
			Expect(guest.call(" -xf ")).To(BeNil())
		})

		It("refuses an archive with a set-user-ID file that root owns", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				tar.Header{Name: "home/kvarn/state/sh", Typeflag: tar.TypeReg, Mode: 0o4755},
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("set-user-ID")))
			Expect(guest.call(" -xf ")).To(BeNil())
		})

		It("refuses an archive with a member that climbs out with ..", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				fileMember("home/kvarn/state/../../../etc/passwd"),
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring(`".." element`)))
			Expect(guest.call(" -xf ")).To(BeNil())
		})

		It("refuses an archive with a member below a symlink member", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				tar.Header{Name: "home/kvarn/state/db", Typeflag: tar.TypeSymlink, Linkname: "sub", Mode: 0o777},
				fileMember("home/kvarn/state/db/passwd"),
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("symlink member")))
			Expect(guest.call(" -xf ")).To(BeNil())
		})

		It("refuses an archive that puts a directory where it put a symlink", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				tar.Header{Name: "home/kvarn/state/db", Typeflag: tar.TypeSymlink, Linkname: "/etc", Mode: 0o777},
				dirMember("home/kvarn/state/db/"),
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("symlink member")))
			Expect(guest.call(" -xf ")).To(BeNil())
		})

		It("refuses an archive with a hard link through a symlink member", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				tar.Header{Name: "home/kvarn/state/db", Typeflag: tar.TypeSymlink, Linkname: "/etc", Mode: 0o777},
				tar.Header{Name: "home/kvarn/state/shadow", Typeflag: tar.TypeLink, Linkname: "home/kvarn/state/db/shadow"},
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).To(MatchError(ContainSubstring("symlink member")))
			Expect(guest.call(" -xf ")).To(BeNil())
		})

		It("restores an archive that holds symlinks beside other members", func() {
			archive = stateArchive(
				dirMember("home/kvarn/state/"),
				dirMember("home/kvarn/state/overlay/"),
				dirMember("home/kvarn/state/overlay/abc/"),
				tar.Header{Name: "home/kvarn/state/overlay/l", Typeflag: tar.TypeSymlink, Linkname: "abc", Mode: 0o777},
				fileMember("home/kvarn/state/overlay/abc/file"),
			)
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())

			_, err := preview.Restore(ctx, opts(project.PreviewState{}))
			Expect(err).NotTo(HaveOccurred())
			Expect(guest.call(" -xf ")).NotTo(BeNil())
		})

		It("fails the boot when a restore hook fails, rather than coming up empty", func() {
			Expect(store.Save(id, snapshot.Meta{}, bytes.NewReader(archive))).To(Succeed())
			guest.shellExit = 1

			_, err := preview.Restore(ctx, opts(project.PreviewState{
				Restore: []project.Step{{Name: "Load database", Run: "pg_restore"}},
			}))
			Expect(err).To(MatchError(ContainSubstring(`state restore step "Load database"`)))
		})
	})
})
