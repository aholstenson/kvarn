package trust_test

import (
	orchcfg "github.com/aholstenson/kvarn/internal/config/orchestrator"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/config/trust"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func ptr(v bool) *bool { return &v }

// option names one trust option in all three layers, so each layer
// combination is checked for every option.
type option struct {
	setProject  func(*project.GuestGit, *bool)
	setOperator func(*orchcfg.GuestGit, *bool)
	get         func(trust.GuestGit) bool
}

var options = map[string]option{
	"allow_submodule_changes": {
		setProject:  func(g *project.GuestGit, v *bool) { g.AllowSubmoduleChanges = v },
		setOperator: func(g *orchcfg.GuestGit, v *bool) { g.AllowSubmoduleChanges = v },
		get:         func(g trust.GuestGit) bool { return g.AllowSubmoduleChanges },
	},
	"allow_other_identities": {
		setProject:  func(g *project.GuestGit, v *bool) { g.AllowOtherIdentities = v },
		setOperator: func(g *orchcfg.GuestGit, v *bool) { g.AllowOtherIdentities = v },
		get:         func(g trust.GuestGit) bool { return g.AllowOtherIdentities },
	},
	"allow_all_branches": {
		setProject:  func(g *project.GuestGit, v *bool) { g.AllowAllBranches = v },
		setOperator: func(g *orchcfg.GuestGit, v *bool) { g.AllowAllBranches = v },
		get:         func(g trust.GuestGit) bool { return g.AllowAllBranches },
	},
}

var _ = Describe("ResolveGuestGit", func() {
	for name, opt := range options {
		Describe(name, func() {
			DescribeTable("resolves project, then operator, then false",
				func(projectValue, operatorValue *bool, want bool) {
					var pg project.GuestGit
					opt.setProject(&pg, projectValue)
					var og orchcfg.GuestGit
					opt.setOperator(&og, operatorValue)

					got := trust.ResolveGuestGit(&project.Project{Name: "app", GuestGit: pg}, og)
					Expect(opt.get(got)).To(Equal(want))
				},
				Entry("neither layer set", nil, nil, false),
				Entry("operator allows", nil, ptr(true), true),
				Entry("operator refuses", nil, ptr(false), false),
				Entry("project allows", ptr(true), nil, true),
				Entry("project refuses", ptr(false), nil, false),
				Entry("project allows over operator refusal", ptr(true), ptr(false), true),
				Entry("project refuses over operator allowance", ptr(false), ptr(true), false),
				Entry("both allow", ptr(true), ptr(true), true),
				Entry("both refuse", ptr(false), ptr(false), false),
			)

			It("uses the operator layer when there is no project", func() {
				var og orchcfg.GuestGit
				opt.setOperator(&og, ptr(true))
				Expect(opt.get(trust.ResolveGuestGit(nil, og))).To(BeTrue())
			})
		})
	}

	It("refuses everything when nothing is configured", func() {
		Expect(trust.ResolveGuestGit(nil, orchcfg.GuestGit{})).To(Equal(trust.GuestGit{}))
		Expect(trust.ResolveGuestGit(&project.Project{Name: "app"}, orchcfg.GuestGit{})).To(Equal(trust.GuestGit{}))
	})

	It("resolves each option on its own", func() {
		got := trust.ResolveGuestGit(
			&project.Project{Name: "app", GuestGit: project.GuestGit{AllowAllBranches: ptr(true)}},
			orchcfg.GuestGit{AllowSubmoduleChanges: ptr(true), AllowAllBranches: ptr(false)},
		)
		Expect(got).To(Equal(trust.GuestGit{
			AllowSubmoduleChanges: true,
			AllowOtherIdentities:  false,
			AllowAllBranches:      true,
		}))
	})
})
