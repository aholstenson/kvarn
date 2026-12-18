package gitserve_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/gitserve"
)

const ns = "origin"

// gitEnv isolates the client git from the configuration of the machine that
// runs the specs, and keeps it off any HTTP proxy.
func gitEnv(home string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToLower(key) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy", "home":
			continue
		}
		if strings.HasPrefix(key, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"HOME="+home,
		"XDG_CONFIG_HOME="+home,
		"NO_PROXY=*",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com",
	)
}

var _ = Describe("Handler", func() {
	var (
		tmp      string
		home     string
		served   string
		srv      *httptest.Server
		url      string
		refresh  func(ctx context.Context) error
		refreshN atomic.Int32
		maxBody  int64
	)

	// gitRun runs the client git and returns its combined output and error.
	gitRun := func(dir string, args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = gitEnv(home)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	git := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := gitRun(dir, args...)
		Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
		return out
	}

	// commitIn makes a commit with one file in served and points ref at it.
	commitIn := func(ref, file string, parent string) string {
		GinkgoHelper()
		blob := strings.TrimSpace(gitInput(served, file+"\n", "hash-object", "-w", "--stdin"))
		tree := strings.TrimSpace(gitInput(served, "100644 blob "+blob+"\t"+file+"\n", "mktree"))
		args := []string{"commit-tree", tree, "-m", file}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		sha := git(served, args...)
		git(served, "update-ref", ref, sha)
		return sha
	}

	BeforeEach(func() {
		tmp = GinkgoT().TempDir()
		home = filepath.Join(tmp, "home")
		Expect(os.Mkdir(home, 0o755)).To(Succeed())
		served = filepath.Join(tmp, "served")
		Expect(os.Mkdir(served, 0o755)).To(Succeed())
		git(served, "init", "-q", "-b", "work")

		refreshN.Store(0)
		refresh = func(context.Context) error { return nil }
		maxBody = 0
	})

	JustBeforeEach(func() {
		h := gitserve.NewHandler(gitserve.Options{
			RepoDir:   served,
			Namespace: ns,
			Refresh: func(ctx context.Context) error {
				refreshN.Add(1)
				return refresh(ctx)
			},
			MaxRequestBytes: maxBody,
		})
		srv = httptest.NewServer(h)
		DeferCleanup(srv.Close)
		url = srv.URL + "/repo.git"
	})

	Context("with branches in the namespace", func() {
		var mainTip, devTip, hidden string

		BeforeEach(func() {
			mainTip = commitIn("refs/namespaces/origin/refs/heads/main", "main.txt", "")
			devTip = commitIn("refs/namespaces/origin/refs/heads/develop", "develop.txt", mainTip)
			hidden = commitIn("refs/heads/secret", "secret.txt", "")
			git(served, "symbolic-ref", "refs/namespaces/origin/HEAD", "refs/namespaces/origin/refs/heads/main")
		})

		for _, version := range []string{"0", "2"} {
			It("clones and fetches over protocol v"+version, func() {
				clone := filepath.Join(tmp, "clone")
				git(tmp, "-c", "protocol.version="+version, "clone", "-q", url, clone)
				Expect(git(clone, "rev-parse", "HEAD")).To(Equal(mainTip))
				Expect(git(clone, "rev-parse", "refs/remotes/origin/develop")).To(Equal(devTip))

				refs := git(clone, "for-each-ref", "--format=%(refname)")
				Expect(refs).NotTo(ContainSubstring("secret"))
				Expect(refs).NotTo(ContainSubstring("namespaces"))
				_, err := gitRun(clone, "cat-file", "-e", hidden)
				Expect(err).To(HaveOccurred())

				lsRemote := git(clone, "-c", "protocol.version="+version, "ls-remote", "origin")
				Expect(lsRemote).To(ContainSubstring("refs/heads/main"))
				Expect(lsRemote).NotTo(ContainSubstring("secret"))
				Expect(lsRemote).NotTo(ContainSubstring("namespaces"))

				// The refresh is what moves the branch, so the fetch can see
				// the new commit only when the refresh ran before the refs
				// were advertised.
				var newTip string
				refresh = func(context.Context) error {
					if newTip == "" {
						newTip = commitIn("refs/namespaces/origin/refs/heads/develop", "next.txt", devTip)
					}
					return nil
				}
				before := refreshN.Load()
				git(clone, "-c", "protocol.version="+version, "fetch", "-q", "origin")
				Expect(refreshN.Load() - before).To(BeNumerically(">=", 1))
				Expect(git(clone, "rev-parse", "refs/remotes/origin/develop")).To(Equal(newTip))

				before = refreshN.Load()
				git(clone, "-c", "protocol.version="+version, "fetch", "-q", "origin")
				Expect(refreshN.Load() - before).To(BeNumerically(">=", 1))
			})

			It("refuses a push over protocol v"+version, func() {
				clone := filepath.Join(tmp, "clone")
				git(tmp, "-c", "protocol.version="+version, "clone", "-q", url, clone)
				out, err := gitRun(clone, "-c", "protocol.version="+version, "push", "origin", "HEAD:refs/heads/new")
				Expect(err).To(HaveOccurred())
				Expect(out).To(ContainSubstring("pushing is not possible"))
				Expect(out).To(ContainSubstring("the user submits"))
				_, err = gitRun(served, "rev-parse", "--verify", "--quiet", "refs/namespaces/origin/refs/heads/new")
				Expect(err).To(HaveOccurred())
			})

			It("shows a refresh error to the client over protocol v"+version, func() {
				refresh = func(context.Context) error {
					return &gitserve.PublicError{Message: "the base branch is gone", Err: errors.New("https://token@forge/x")}
				}
				out, err := gitRun(tmp, "-c", "protocol.version="+version, "ls-remote", url)
				Expect(err).To(HaveOccurred())
				Expect(out).To(ContainSubstring("remote: the base branch is gone"))
				Expect(out).NotTo(ContainSubstring("token"))
			})
		}

		It("hides the detail of a refresh error that is not public", func() {
			refresh = func(context.Context) error { return errors.New("fetch https://token@forge/x failed") }
			out, err := gitRun(tmp, "ls-remote", url)
			Expect(err).To(HaveOccurred())
			Expect(out).To(ContainSubstring("could not get the newest branches"))
			Expect(out).NotTo(ContainSubstring("token"))
		})

		It("serves a v2 request with a gzip body", func() {
			var body bytes.Buffer
			gz := gzip.NewWriter(&body)
			_, _ = io.WriteString(gz, "0014command=ls-refs\n00010000")
			Expect(gz.Close()).To(Succeed())

			req, err := http.NewRequest(http.MethodPost, url+"/git-upload-pack", &body)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
			req.Header.Set("Content-Encoding", "gzip")
			req.Header.Set("Git-Protocol", "version=2")
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()
			out, _ := io.ReadAll(resp.Body)
			Expect(resp.StatusCode).To(Equal(http.StatusOK), string(out))
			Expect(string(out)).To(ContainSubstring(devTip + " refs/heads/develop"))
			Expect(string(out)).NotTo(ContainSubstring("secret"))
		})

		Context("with a small body limit", func() {
			BeforeEach(func() { maxBody = 64 })

			It("refuses a larger request", func() {
				req, err := http.NewRequest(http.MethodPost, url+"/git-upload-pack",
					strings.NewReader(strings.Repeat("0032have "+mainTip+"\n", 10)))
				Expect(err).NotTo(HaveOccurred())
				req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
				resp, err := http.DefaultClient.Do(req)
				Expect(err).NotTo(HaveOccurred())
				resp.Body.Close()
				Expect(resp.StatusCode).To(Equal(http.StatusRequestEntityTooLarge))
			})

			It("refuses a gzip request that expands past the limit", func() {
				var body bytes.Buffer
				gz := gzip.NewWriter(&body)
				_, _ = io.WriteString(gz, strings.Repeat("0", 4096))
				Expect(gz.Close()).To(Succeed())
				Expect(body.Len()).To(BeNumerically("<", 64))

				req, err := http.NewRequest(http.MethodPost, url+"/git-upload-pack", &body)
				Expect(err).NotTo(HaveOccurred())
				req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
				req.Header.Set("Content-Encoding", "gzip")
				resp, err := http.DefaultClient.Do(req)
				Expect(err).NotTo(HaveOccurred())
				resp.Body.Close()
				Expect(resp.StatusCode).To(Equal(http.StatusRequestEntityTooLarge))
			})
		})
	})

	It("refuses the dumb protocol", func() {
		for _, path := range []string{"/info/refs", "/HEAD", "/objects/info/packs"} {
			resp, err := http.Get(url + path)
			Expect(err).NotTo(HaveOccurred())
			resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden), path)
		}
		Expect(refreshN.Load()).To(BeZero())
	})

	It("refuses receive-pack requests", func() {
		resp, err := http.Get(url + "/info/refs?service=git-receive-pack")
		Expect(err).NotTo(HaveOccurred())
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
		Expect(string(out)).To(ContainSubstring("pushing is not possible"))

		resp, err = http.Post(url+"/git-receive-pack", "application/x-git-receive-pack-request", strings.NewReader("0000"))
		Expect(err).NotTo(HaveOccurred())
		resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
		Expect(refreshN.Load()).To(BeZero())
	})
})

// gitInput runs git in dir with stdin and fails the spec if it does not
// succeed.
func gitInput(dir, stdin string, args ...string) string {
	GinkgoHelper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(dir)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
	return string(out)
}
