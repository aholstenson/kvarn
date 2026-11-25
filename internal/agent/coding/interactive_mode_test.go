package coding_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
)

var _ = Describe("interactive modes", func() {
	prompt := func(m *coding.Mode) string {
		return m.SystemPrompt("p", "r", "b", nil, nil, forgeconfig.Content{})
	}

	It("offers a built-in that writes changes and delivers only on submit", func() {
		m, err := coding.ModeByName("interactive")
		Expect(err).NotTo(HaveOccurred())
		Expect(m.Interactive()).To(BeTrue())
		Expect(agent.IsInteractive(m)).To(BeTrue())
		Expect(m.WritesChanges()).To(BeTrue(), "a submit delivers through the mode's sinks")
		Expect(m.DeliversTo(coding.SinkNewPullRequest)).To(BeTrue())
		Expect(agent.IsInteractive(coding.ModeAuto)).To(BeFalse())
	})

	It("invites questions instead of forbidding them", func() {
		p := prompt(coding.ModeInteractive)
		Expect(p).To(ContainSubstring("ask_user"))
		Expect(p).To(ContainSubstring("## Conversation"))
		Expect(p).To(ContainSubstring("Nothing is delivered until the user submits"))
		Expect(p).NotTo(ContainSubstring("Do not ask questions"))
		Expect(p).NotTo(ContainSubstring("There is no interactive user"))
	})

	It("turns any mode into its conversation form without changing the original", func() {
		m := coding.ModeImplement.AsInteractive()
		Expect(m.Interactive()).To(BeTrue())
		Expect(m.Name).To(Equal("implement"))
		Expect(m.Deliver).To(Equal(coding.ModeImplement.Deliver))
		Expect(prompt(m)).To(ContainSubstring("## Plan before you edit"))
		Expect(prompt(m)).NotTo(ContainSubstring("Do not ask questions"))
		Expect(prompt(m)).NotTo(ContainSubstring("This summary will be used for the commit message"))

		Expect(coding.ModeImplement.Interactive()).To(BeFalse())
		Expect(prompt(coding.ModeImplement)).To(ContainSubstring("Do not ask questions"))
		Expect(coding.ModeInteractive.AsInteractive()).To(BeIdenticalTo(coding.ModeInteractive))
	})

	It("leaves the submit promise out of a read-only conversation", func() {
		p := prompt(coding.ModeReview.AsInteractive())
		Expect(p).To(ContainSubstring("ask_user"))
		Expect(p).NotTo(ContainSubstring("Nothing is delivered until the user submits"))
	})

	It("is inherited by a mode that extends it", func() {
		reg, err := coding.Merge(map[string]coding.Spec{"pair": {Extends: "interactive", Prompt: "Be brief."}})
		Expect(err).NotTo(HaveOccurred())
		Expect(reg["pair"].Interactive()).To(BeTrue())
		Expect(prompt(reg["pair"])).To(ContainSubstring("Be brief."))
	})

	It("cannot run as an autonomous job", func() {
		a := coding.NewCodingAgent(nil)
		_, err := a.Start(context.Background(), &agent.Context{Mode: coding.ModeInteractive})
		Expect(err).To(MatchError(ContainSubstring("interactive")))
	})
})
