package git_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

var _ = Describe("Bundle limits", func() {
	const (
		headRef = "refs/kvarn/export/head"
		wipRef  = "refs/kvarn/export/wip"
	)
	var (
		ctx   context.Context
		tmp   string
		host  string
		guest string
		base  string
		allow scmgit.BundleOption
	)

	BeforeEach(func() {
		ctx = context.Background()
		tmp = GinkgoT().TempDir()
		host = filepath.Join(tmp, "host")
		runGit(tmp, "init", "-q", "-b", "main", host)
		writeFile(host, "a.txt", "a\n")
		base = commitAs(host, "base")

		guest = filepath.Join(tmp, "guest")
		runGit(tmp, "clone", "-q", host, guest)
		writeFile(guest, "b.txt", "b\n")
		tip := commitAs(guest, "add b")
		runGit(guest, "update-ref", headRef, tip)
		allow = scmgit.AllowRefs(headRef, wipRef)
	})

	notFetched := func() {
		GinkgoHelper()
		Expect(exec.Command("git", "-C", host, "rev-parse", "--verify", "--quiet", "refs/kvarn/import/head").Run()).NotTo(Succeed())
	}

	It("fetches a bundle whose refs are all allowed", func() {
		path := filepath.Join(tmp, "ok.bundle")
		runGit(guest, "bundle", "create", "-q", path, headRef, "^"+base)
		Expect(scmgit.FetchBundle(ctx, host, path, []string{"+refs/kvarn/export/*:refs/kvarn/import/*"}, allow)).To(Succeed())
		Expect(runGit(host, "rev-parse", "refs/kvarn/import/head")).To(Equal(runGit(guest, "rev-parse", headRef)))
	})

	It("refuses a bundle with a ref that is not allowed", func() {
		runGit(guest, "update-ref", "refs/kvarn/export/extra", "HEAD")
		path := filepath.Join(tmp, "extra.bundle")
		runGit(guest, "bundle", "create", "-q", path, headRef, "refs/kvarn/export/extra", "^"+base)

		err := scmgit.VerifyBundle(ctx, host, path, allow)
		Expect(err).To(MatchError(ContainSubstring(`"refs/kvarn/export/extra" is not allowed`)))
		err = scmgit.FetchBundle(ctx, host, path, []string{"+refs/kvarn/export/*:refs/kvarn/import/*"}, allow)
		Expect(err).To(MatchError(ContainSubstring("is not allowed")))
		notFetched()
		Expect(scmgit.VerifyBundle(ctx, host, path)).To(Succeed(), "without the option any ref is accepted")
	})

	It("refuses a bundle that names a ref two times", func() {
		oid := runGit(guest, "rev-parse", "HEAD")
		path := filepath.Join(tmp, "twice.bundle")
		header := "# v2 git bundle\n" + oid + " " + headRef + "\n" + oid + " " + headRef + "\n\n"
		Expect(os.WriteFile(path, []byte(header+"PACK"), 0o644)).To(Succeed())
		Expect(scmgit.VerifyBundle(ctx, host, path)).To(MatchError(ContainSubstring("more than once")))
	})

	It("refuses a delta that expands past the allocation limit", func() {
		// A 1 MiB blob of zeros and a delta of a few bytes that copies it
		// 600 times: a pack of about 2 KiB that describes a 600 MiB object.
		baseBlob := make([]byte, 1<<20)
		const copies = 600
		var delta bytes.Buffer
		delta.Write(varint(len(baseBlob)))
		delta.Write(varint(copies * len(baseBlob)))
		for range copies {
			// Copy from offset 0 (no offset bytes) with the size in the
			// third size byte only: 0x10 << 16 = 1 MiB.
			delta.Write([]byte{0x80 | 0x40, 0x10})
		}

		var pack bytes.Buffer
		pack.WriteString("PACK")
		_ = binary.Write(&pack, binary.BigEndian, uint32(2))
		_ = binary.Write(&pack, binary.BigEndian, uint32(2))
		baseOffset := pack.Len()
		pack.Write(objectHeader(3, len(baseBlob))) // blob
		pack.Write(deflate(baseBlob))
		deltaOffset := pack.Len()
		pack.Write(objectHeader(6, delta.Len())) // ofs-delta
		pack.Write(ofsDeltaOffset(deltaOffset - baseOffset))
		pack.Write(deflate(delta.Bytes()))
		sum := sha1.Sum(pack.Bytes())
		pack.Write(sum[:])

		blobOID := gitWith(guest, nil, string(baseBlob), "hash-object", "--stdin")
		path := filepath.Join(tmp, "huge.bundle")
		header := "# v2 git bundle\n" + blobOID + " " + headRef + "\n\n"
		Expect(os.WriteFile(path, append([]byte(header), pack.Bytes()...), 0o644)).To(Succeed())

		err := scmgit.FetchBundle(ctx, host, path, []string{"+refs/kvarn/export/*:refs/kvarn/import/*"}, allow)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("check bundle objects"))
		Expect(err.Error()).To(ContainSubstring("over limit"))
		notFetched()
	})
})

// varint is the size encoding of a git delta: 7 bits a byte, low bits first.
func varint(n int) []byte {
	var out []byte
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

// objectHeader is the type and size header of a pack entry.
func objectHeader(typ, size int) []byte {
	b := byte(typ<<4) | byte(size&0x0f)
	size >>= 4
	var out []byte
	for size > 0 {
		out = append(out, b|0x80)
		b = byte(size & 0x7f)
		size >>= 7
	}
	return append(out, b)
}

// ofsDeltaOffset encodes the distance back to the base of an ofs-delta.
func ofsDeltaOffset(ofs int) []byte {
	out := []byte{byte(ofs & 0x7f)}
	for ofs >>= 7; ofs > 0; ofs >>= 7 {
		ofs--
		out = append([]byte{0x80 | byte(ofs&0x7f)}, out...)
	}
	return out
}

func deflate(data []byte) []byte {
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	_, _ = w.Write(data)
	_ = w.Close()
	return buf.Bytes()
}
