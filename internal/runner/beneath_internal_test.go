package runner

import (
	"context"
	"os"
	"path/filepath"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The file tools run as root for an agent that is not, so a symlink the agent
// made in its workspace must not carry a read, an edit or a write outside it.
var _ = Describe("file tools and symlinks", func() {
	var (
		h       *Handler
		ctx     context.Context
		ws      string
		outside string
		secret  string
	)

	BeforeEach(func() {
		h = NewHandler()
		ctx = context.Background()
		base := GinkgoT().TempDir()
		ws = filepath.Join(base, "workspace")
		outside = filepath.Join(base, "outside")
		Expect(os.Mkdir(ws, 0o755)).To(Succeed())
		Expect(os.Mkdir(outside, 0o755)).To(Succeed())
		secret = filepath.Join(outside, "secret.txt")
		Expect(os.WriteFile(secret, []byte("secret\n"), 0o600)).To(Succeed())
	})

	expectRefused := func(err error) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err.Error()).To(ContainSubstring("leads outside the working directory through a symlink"))
	}

	It("refuses to read a file through a symlink that points outside", func() {
		Expect(os.Symlink(secret, filepath.Join(ws, "link"))).To(Succeed())

		_, err := h.ReadFile(ctx, &v1.ReadFileRequest{WorkingDir: ws, Path: "link"})
		expectRefused(err)
	})

	It("refuses to read a file through a relative symlink that climbs out", func() {
		Expect(os.Symlink("../outside/secret.txt", filepath.Join(ws, "link"))).To(Succeed())

		_, err := h.ReadFile(ctx, &v1.ReadFileRequest{WorkingDir: ws, Path: "link"})
		expectRefused(err)
	})

	It("refuses to write through a symlinked directory that points outside", func() {
		Expect(os.Symlink(outside, filepath.Join(ws, "dir"))).To(Succeed())

		_, err := h.WriteFile(ctx, &v1.WriteFileRequest{WorkingDir: ws, Path: "dir/new.txt", Content: []byte("x\n")})
		expectRefused(err)
		Expect(filepath.Join(outside, "new.txt")).NotTo(BeAnExistingFile())
	})

	It("refuses to overwrite a file outside through a symlink", func() {
		Expect(os.Symlink(secret, filepath.Join(ws, "link"))).To(Succeed())

		_, err := h.WriteFile(ctx, &v1.WriteFileRequest{
			WorkingDir: ws, Path: "link", Content: []byte("x\n"), ExpectedVersion: hashFile([]byte("secret\n")),
		})
		expectRefused(err)
		Expect(os.ReadFile(secret)).To(Equal([]byte("secret\n")))
	})

	It("refuses to edit a file outside through a symlinked directory", func() {
		Expect(os.Symlink(outside, filepath.Join(ws, "dir"))).To(Succeed())

		_, err := h.EditFile(ctx, &v1.EditFileRequest{
			WorkingDir: ws,
			Path:       "dir/secret.txt",
			Operations: []*v1.EditOperation{{Op: v1.EditOp_EDIT_OP_INSERT_AFTER, Line: 0, Lines: []string{"x"}}},
		})
		expectRefused(err)
		Expect(os.ReadFile(secret)).To(Equal([]byte("secret\n")))
	})

	It("still follows a relative symlink that stays inside", func() {
		Expect(os.Mkdir(filepath.Join(ws, "src"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(ws, "src", "a.txt"), []byte("one\n"), 0o644)).To(Succeed())
		Expect(os.Symlink("src", filepath.Join(ws, "alias"))).To(Succeed())

		resp, err := h.ReadFile(ctx, &v1.ReadFileRequest{WorkingDir: ws, Path: "alias/a.txt"})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Lines).To(HaveLen(1))
		Expect(resp.Lines[0].Content).To(Equal("one"))
	})

	It("writes a new file in a new directory", func() {
		_, err := h.WriteFile(ctx, &v1.WriteFileRequest{WorkingDir: ws, Path: "a/b/new.txt", Content: []byte("x\n")})
		Expect(err).NotTo(HaveOccurred())
		Expect(os.ReadFile(filepath.Join(ws, "a", "b", "new.txt"))).To(Equal([]byte("x\n")))
		info, err := os.Stat(filepath.Join(ws, "a", "b", "new.txt"))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o644)))
	})

	// isPathEscape matches the text of an os error that has no exported value.
	// This fails if a Go release changes that text, before the file tools
	// start to report an escape as an internal error.
	It("recognizes the error os.Root gives for an escape", func() {
		root, err := os.OpenRoot(ws)
		Expect(err).NotTo(HaveOccurred())
		defer root.Close()

		_, err = root.Stat("../outside/secret.txt")
		Expect(isPathEscape(err)).To(BeTrue(), "unexpected error: %v", err)
	})
})
