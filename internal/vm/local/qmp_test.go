package local_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

// qmpReply is what a fake QMP handler answers: a return value, an error
// class and description, or a closed connection.
type qmpReply struct {
	ret   any
	class string
	desc  string
	close bool
}

// fakeQMP is a QMP server on a unix socket. It serves one session at a time,
// like QEMU, sends an event before every reply, and records each command.
type fakeQMP struct {
	path    string
	ln      net.Listener
	handler func(cmd string, args map[string]any) qmpReply

	mu       sync.Mutex
	commands []string
	args     map[string]map[string]any
}

func newFakeQMP(handler func(cmd string, args map[string]any) qmpReply) *fakeQMP {
	// macOS limits a unix socket path to 104 bytes, which a Ginkgo temp dir
	// can pass.
	dir, err := os.MkdirTemp("", "qmp")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(dir) })
	f := &fakeQMP{path: filepath.Join(dir, "qmp.sock"), handler: handler, args: map[string]map[string]any{}}
	return f
}

func (f *fakeQMP) start() {
	ln, err := net.Listen("unix", f.path)
	Expect(err).NotTo(HaveOccurred())
	f.ln = ln
	DeferCleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.serve(conn)
		}
	}()
}

func (f *fakeQMP) serve(conn net.Conn) {
	defer conn.Close()
	enc := json.NewEncoder(conn)
	dec := json.NewDecoder(conn)
	_ = enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{}}})
	for {
		var req struct {
			Execute   string          `json:"execute"`
			Arguments map[string]any  `json:"arguments"`
			ID        json.RawMessage `json:"id"`
		}
		if err := dec.Decode(&req); err != nil {
			return
		}
		f.mu.Lock()
		f.commands = append(f.commands, req.Execute)
		f.args[req.Execute] = req.Arguments
		f.mu.Unlock()

		reply := qmpReply{ret: map[string]any{}}
		if req.Execute != "qmp_capabilities" {
			reply = f.handler(req.Execute, req.Arguments)
		}
		if reply.close {
			return
		}
		_ = enc.Encode(map[string]any{"event": "SOMETHING", "data": map[string]any{}})
		msg := map[string]any{"id": req.ID}
		if reply.class != "" {
			msg["error"] = map[string]any{"class": reply.class, "desc": reply.desc}
		} else {
			if reply.ret == nil {
				reply.ret = map[string]any{}
			}
			msg["return"] = reply.ret
		}
		_ = enc.Encode(msg)
	}
}

func (f *fakeQMP) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

func (f *fakeQMP) argsOf(cmd string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.args[cmd]
}

var _ = Describe("QMP client", func() {
	var ctx context.Context

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		DeferCleanup(cancel)
	})

	dial := func(f *fakeQMP) *local.QMPSession {
		s, err := local.DialQMP(ctx, f.path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(s.Close)
		return s
	}

	statusHandler := func(status string) func(string, map[string]any) qmpReply {
		return func(cmd string, _ map[string]any) qmpReply {
			if cmd == "query-status" {
				return qmpReply{ret: map[string]any{"status": status, "running": status == "running"}}
			}
			return qmpReply{}
		}
	}

	It("waits for the socket and negotiates capabilities", func() {
		f := newFakeQMP(statusHandler("running"))
		go func() {
			defer GinkgoRecover()
			time.Sleep(300 * time.Millisecond)
			f.start()
		}()
		s := dial(f)
		var st struct {
			Status string `json:"status"`
		}
		Expect(s.Execute(ctx, "query-status", nil, &st)).To(Succeed())
		Expect(st.Status).To(Equal("running"))
		Expect(f.sent()).To(Equal([]string{"qmp_capabilities", "query-status"}))
	})

	It("gives up when the socket never appears", func() {
		f := newFakeQMP(statusHandler("running"))
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		_, err := local.DialQMP(short, f.path)
		Expect(err).To(MatchError(context.DeadlineExceeded))
	})

	It("returns QEMU's error class and description", func() {
		f := newFakeQMP(func(string, map[string]any) qmpReply {
			return qmpReply{class: "GenericError", desc: "no such thing"}
		})
		f.start()
		err := dial(f).Execute(ctx, "nothing", nil, nil)
		Expect(err).To(MatchError(And(ContainSubstring("GenericError"), ContainSubstring("no such thing"))))
	})

	Describe("pause and unpause", func() {
		It("stops a running VM", func() {
			f := newFakeQMP(statusHandler("running"))
			f.start()
			Expect(dial(f).Pause(ctx)).To(Succeed())
			Expect(f.sent()).To(ContainElement("stop"))
		})

		It("leaves a paused VM paused", func() {
			f := newFakeQMP(statusHandler("paused"))
			f.start()
			Expect(dial(f).Pause(ctx)).To(Succeed())
			Expect(f.sent()).NotTo(ContainElement("stop"))
		})

		It("refuses to pause a VM that shut down", func() {
			f := newFakeQMP(statusHandler("shutdown"))
			f.start()
			Expect(dial(f).Pause(ctx)).To(MatchError(ContainSubstring("shutdown")))
		})

		It("continues a paused VM", func() {
			f := newFakeQMP(statusHandler("paused"))
			f.start()
			Expect(dial(f).Unpause(ctx)).To(Succeed())
			Expect(f.sent()).To(ContainElement("cont"))
		})

		It("continues a VM whose state was saved", func() {
			f := newFakeQMP(statusHandler("postmigrate"))
			f.start()
			Expect(dial(f).Unpause(ctx)).To(Succeed())
			Expect(f.sent()).To(ContainElement("cont"))
		})

		It("leaves a running VM running", func() {
			f := newFakeQMP(statusHandler("running"))
			f.start()
			Expect(dial(f).Unpause(ctx)).To(Succeed())
			Expect(f.sent()).NotTo(ContainElement("cont"))
		})
	})

	// migration answers query-migrate with each status in turn and keeps
	// the last one.
	migration := func(statuses ...string) func(string, map[string]any) qmpReply {
		var mu sync.Mutex
		return func(cmd string, _ map[string]any) qmpReply {
			if cmd != "query-migrate" {
				return qmpReply{}
			}
			mu.Lock()
			defer mu.Unlock()
			st := statuses[0]
			if len(statuses) > 1 {
				statuses = statuses[1:]
			}
			ret := map[string]any{"status": st}
			if st == "failed" {
				ret["error-desc"] = "disk full"
			}
			return qmpReply{ret: ret}
		}
	}

	Describe("saveState", func() {
		It("raises the bandwidth, migrates to the URI and waits for completion", func() {
			f := newFakeQMP(migration("setup", "active", "active", "completed"))
			f.start()
			Expect(dial(f).SaveState(ctx, "file:/snap/state.qemu")).To(Succeed())

			Expect(f.sent()).To(HaveExactElements(
				"qmp_capabilities", "migrate-set-parameters", "migrate",
				"query-migrate", "query-migrate", "query-migrate", "query-migrate"))
			Expect(f.argsOf("migrate")).To(HaveKeyWithValue("uri", "file:/snap/state.qemu"))
			Expect(f.argsOf("migrate-set-parameters")).To(HaveKey("max-bandwidth"))
		})

		It("reports a failed migration with its reason", func() {
			f := newFakeQMP(migration("active", "failed"))
			f.start()
			Expect(dial(f).SaveState(ctx, "file:/x")).To(MatchError(ContainSubstring("disk full")))
		})

		It("cancels a migration that outlives the context", func() {
			var mu sync.Mutex
			cancelled := false
			f := newFakeQMP(func(cmd string, _ map[string]any) qmpReply {
				mu.Lock()
				defer mu.Unlock()
				switch cmd {
				case "migrate_cancel":
					cancelled = true
				case "query-migrate":
					if cancelled {
						return qmpReply{ret: map[string]any{"status": "cancelled"}}
					}
					return qmpReply{ret: map[string]any{"status": "active"}}
				}
				return qmpReply{}
			})
			f.start()
			s := dial(f)
			short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			err := s.SaveState(short, "file:/x")
			Expect(err).To(MatchError(context.DeadlineExceeded))
			Expect(f.sent()).To(ContainElement("migrate_cancel"))
		})
	})

	It("loads a state from the URI and waits for completion", func() {
		f := newFakeQMP(migration("none", "active", "completed"))
		f.start()
		Expect(dial(f).LoadState(ctx, "exec:cat '/snap/state.qemu'")).To(Succeed())
		Expect(f.argsOf("migrate-incoming")).To(HaveKeyWithValue("uri", "exec:cat '/snap/state.qemu'"))
	})

	It("reads the version and resolves the machine alias", func() {
		f := newFakeQMP(func(cmd string, _ map[string]any) qmpReply {
			switch cmd {
			case "query-version":
				return qmpReply{ret: map[string]any{"qemu": map[string]any{"major": 8, "minor": 2, "micro": 2}, "package": ""}}
			case "query-machines":
				return qmpReply{ret: []map[string]any{
					{"name": "pc-i440fx-8.2", "alias": "pc", "is-default": true},
					{"name": "pc-q35-8.2", "alias": "q35"},
					{"name": "pc-q35-8.1"},
				}}
			}
			return qmpReply{}
		})
		f.start()
		s := dial(f)
		v, err := s.Version(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal(local.QEMUVersion{Major: 8, Minor: 2, Micro: 2}))
		mt, err := s.MachineType(ctx, "q35")
		Expect(err).NotTo(HaveOccurred())
		Expect(mt).To(Equal("pc-q35-8.2"))
	})

	It("treats a socket that closes on quit as success", func() {
		f := newFakeQMP(func(cmd string, _ map[string]any) qmpReply {
			return qmpReply{close: cmd == "quit"}
		})
		f.start()
		Expect(dial(f).Quit(ctx)).To(Succeed())
	})

	It("fails a command when QEMU goes away", func() {
		f := newFakeQMP(func(string, map[string]any) qmpReply { return qmpReply{close: true} })
		f.start()
		err := dial(f).Execute(ctx, "query-status", nil, nil)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeFalse())
	})
})
