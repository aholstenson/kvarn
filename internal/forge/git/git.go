package forgegit

import (
	"context"
	"errors"
	"fmt"

	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/scm"
	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

// Git is a forge implementation for plain git repositories without a hosting
// platform. It supports cloning and pushing but cannot create pull requests.
type Git struct{}

func New() *Git {
	return &Git{}
}

func (g *Git) SCM() scm.SCM {
	return &scmgit.Git{}
}

func (g *Git) ResolveCloneURL(repo string) (string, error) {
	return repo, nil
}

// ResolveCredentials returns a static source: plain git credentials are
// long-lived values from config, with nothing to refresh.
func (g *Git) ResolveCredentials(_ context.Context, config map[string]string) (scm.CredentialSource, error) {
	creds := &scm.Credentials{}

	if token := config["token"]; token != "" {
		creds.Token = token
	}

	if sshKeyPath := config["ssh_key_path"]; sshKeyPath != "" {
		creds.SSHKey = []byte(sshKeyPath)
	}

	if sshKeyPass := config["ssh_key_pass"]; sshKeyPass != "" {
		creds.SSHKeyPass = sshKeyPass
	}

	if username := config["username"]; username != "" {
		creds.Username = username
	}

	if password := config["password"]; password != "" {
		creds.Password = password
	}

	return scm.StaticCredentials(creds), nil
}

// The pull request methods below fail with a permanent error: a plain git
// host has no pull requests, so a retry cannot succeed.

func (g *Git) CreatePullRequest(_ context.Context, _ forge.CreatePROpts) (*forge.PullRequest, error) {
	return nil, forge.Permanent(errors.New("pull request creation is not supported by the git forge"))
}

func (g *Git) GetPullRequest(_ context.Context, _ forge.GetPROpts) (*forge.PullRequestDetails, error) {
	return nil, forge.Permanent(errors.New("reading pull requests is not supported by the git forge"))
}

func (g *Git) GetPullRequestDiff(_ context.Context, _ forge.GetPROpts) (string, error) {
	return "", forge.Permanent(errors.New("reading pull request diffs is not supported by the git forge"))
}

func (g *Git) PostComment(_ context.Context, _ forge.PostCommentOpts) error {
	return forge.Permanent(errors.New("posting comments is not supported by the git forge"))
}

func (g *Git) UpdatePullRequest(_ context.Context, _ forge.UpdatePROpts) error {
	return forge.Permanent(errors.New("updating pull requests is not supported by the git forge"))
}

// FindPullRequest wraps errors.ErrUnsupported, because a caller that asks
// whether a pull request uses a branch can read that as "no": a plain git
// host has none.
func (g *Git) FindPullRequest(_ context.Context, _ forge.FindPROpts) (*forge.PullRequest, error) {
	return nil, forge.Permanent(fmt.Errorf("finding pull requests is not supported by the git forge: %w", errors.ErrUnsupported))
}

func (g *Git) AddLabels(_ context.Context, _ forge.AddLabelsOpts) error {
	return forge.Permanent(errors.New("adding labels is not supported by the git forge"))
}

func (g *Git) HasComment(_ context.Context, _ forge.HasCommentOpts) (bool, error) {
	return false, forge.Permanent(errors.New("reading comments is not supported by the git forge"))
}
