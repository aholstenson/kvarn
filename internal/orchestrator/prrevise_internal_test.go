package orchestrator

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("pull request text revisions", func() {
	written := &session.PullRequestText{
		Title:       "Add a helper",
		Body:        "Adds a helper.\n\n---\nRun abc",
		Description: "Adds a helper.",
	}

	It("removes kvarn's old footer from a description a person edited", func() {
		Expect(withoutWrittenFooter("Adds a helper.\n\nA reviewer note.\n\n---\nRun abc", written)).
			To(Equal("Adds a helper.\n\nA reviewer note."))
	})

	It("keeps a description without kvarn's footer as it is", func() {
		Expect(withoutWrittenFooter("A person's own text.", written)).To(Equal("A person's own text."))
		Expect(withoutWrittenFooter("A person's own text.", nil)).To(Equal("A person's own text."))
		Expect(withoutWrittenFooter("Text", &session.PullRequestText{Body: "Text", Description: "Text"})).
			To(Equal("Text"), "a body without a footer has nothing to remove")
	})

	It("stores the user's request with the delivery plan", func() {
		plan := deliveryPlan{SessionID: "s1", Revise: &reviseStep{ByRequest: true, Skipped: "the session's budget is spent"}}
		data, err := json.Marshal(plan)
		Expect(err).NotTo(HaveOccurred())
		var back deliveryPlan
		Expect(json.Unmarshal(data, &back)).To(Succeed())
		Expect(back.Revise).To(Equal(plan.Revise))

		var old deliveryPlan
		Expect(json.Unmarshal([]byte(`{"session_id":"s1","revise":{}}`), &old)).To(Succeed())
		Expect(old.Revise).To(Equal(&reviseStep{}), "a plan stored before the request existed is a revision on its own")
	})

	It("names the request in the comment line", func() {
		Expect(prRevisionRequestedNote(true, true)).To(Equal(
			"At the user's request, kvarn replaced the pull request title and description " +
				"with a revision that matches the change as it is now."))
		Expect(prRevisionRequestedNote(false, false)).To(ContainSubstring("They still match the change"))
		Expect(prRevisionSkippedNote("the session's budget is spent")).To(Equal(
			"The pull request title and description were not revised as the user asked: the session's budget is spent."))
	})
})
