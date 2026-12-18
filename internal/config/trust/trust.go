// Package trust resolves the trust options: things that kvarn refuses by
// default and that an operator can allow when they trust the work, for the
// whole host or for one project.
//
// Each option has three layers, and the most specific layer that sets it
// wins:
//
//  1. the project block in projects.toml (for example
//     `[projects.<name>.guest_git]`),
//  2. the host section in orchestrator.toml (for example `[guest_git]`),
//  3. the built-in value, which is always false.
//
// A project can set false to refuse an option that the host allows. A new
// option of this kind goes into this package, with a key in both files, so
// that every option that relaxes a default resolves the same way.
package trust

import (
	orchcfg "github.com/aholstenson/kvarn/internal/config/orchestrator"
	"github.com/aholstenson/kvarn/internal/config/project"
)

// GuestGit is the resolved policy for git work that a guest hands to the host.
type GuestGit struct {
	// AllowSubmoduleChanges accepts guest commits that add, remove or move a
	// gitlink. It is off by default because a gitlink can point to any
	// commit, and kvarn cannot check that commit.
	AllowSubmoduleChanges bool
	// AllowOtherIdentities accepts guest commits whose author or committer is
	// not the configured commit author. It is off by default because another
	// identity hides who made a commit.
	AllowOtherIdentities bool
	// AllowAllBranches lets the guest fetch every branch of the repository.
	// It is off by default because more branches give the agent more to read;
	// without it the guest sees only the branches that its chat works with.
	AllowAllBranches bool
}

// ResolveGuestGit resolves the guest git trust options for proj over the
// operator's [guest_git] section. proj can be nil, for a run that has no
// project entry; then only the operator layer and the built-in false apply.
func ResolveGuestGit(proj *project.Project, operator orchcfg.GuestGit) GuestGit {
	var p project.GuestGit
	if proj != nil {
		p = proj.GuestGit
	}
	return GuestGit{
		AllowSubmoduleChanges: resolve(p.AllowSubmoduleChanges, operator.AllowSubmoduleChanges),
		AllowOtherIdentities:  resolve(p.AllowOtherIdentities, operator.AllowOtherIdentities),
		AllowAllBranches:      resolve(p.AllowAllBranches, operator.AllowAllBranches),
	}
}

// resolve returns the first layer that is set, else false.
func resolve(layers ...*bool) bool {
	for _, v := range layers {
		if v != nil {
			return *v
		}
	}
	return false
}
