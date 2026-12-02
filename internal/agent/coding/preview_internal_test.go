package coding

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	"github.com/aholstenson/kvarn/internal/agent"
)

// fakePreviewControl records what the preview tool asks of the host.
type fakePreviewControl struct {
	status     agent.PreviewStatus
	logs       string
	restarted  agent.PreviewStatus
	restartErr error

	logLines []int
	restarts int
}

func (f *fakePreviewControl) Status(context.Context) (agent.PreviewStatus, error) {
	return f.status, nil
}

func (f *fakePreviewControl) Logs(_ context.Context, lines int) (string, error) {
	f.logLines = append(f.logLines, lines)
	return f.logs, nil
}

func (f *fakePreviewControl) Restart(context.Context) (agent.PreviewStatus, error) {
	f.restarts++
	return f.restarted, f.restartErr
}

var _ = Describe("The preview tool", func() {
	var (
		control *fakePreviewControl
		tool    *previewTool
		ctx     context.Context
	)
	sites := []agent.PreviewSite{{Name: "web", URL: "https://web-ab12cd34.preview.example.com", Port: 3000}}

	BeforeEach(func() {
		ctx = context.Background()
		control = &fakePreviewControl{}
		tool = &previewTool{control: control}
	})

	run := func(in PreviewInput) string {
		GinkgoHelper()
		out, err := tool.Execute(ctx, &in)
		Expect(err).NotTo(HaveOccurred())
		return out.Text
	}

	names := func(tools []llms.ToolDef) []string {
		var out []string
		for _, t := range tools {
			out = append(out, t.Name())
		}
		return out
	}

	It("is offered only when the session serves a preview", func() {
		tk := NewCodingToolkitWithOpts(CodingToolkitOpts{})
		Expect(names(tk.Tools())).NotTo(ContainElement("preview"))
		Expect(names(tk.ReadOnlyTools())).NotTo(ContainElement("preview"))

		tk.preview = control
		Expect(names(tk.Tools())).To(ContainElement("preview"))
		Expect(names(tk.ReadOnlyTools())).To(ContainElement("preview"))

		Expect(names(fullTools(SubAgentDeps{}))).NotTo(ContainElement("preview"))
		Expect(names(readOnlyTools(SubAgentDeps{}))).NotTo(ContainElement("preview"))
	})

	It("does not count as a tool that changes files", func() {
		Expect(ToolMayChangeFiles("preview")).To(BeFalse())
	})

	It("reports the state, the addresses and each serve process", func() {
		control.status = agent.PreviewStatus{
			State: "ready",
			Sites: sites,
			Processes: []agent.PreviewProcess{
				{Name: "web", Running: true},
				{Name: "worker", Running: false, ExitCode: 137},
			},
		}
		text := run(PreviewInput{Action: "status"})
		Expect(text).To(ContainSubstring("State: ready"))
		Expect(text).To(ContainSubstring("web: https://web-ab12cd34.preview.example.com (guest port 3000)"))
		Expect(text).To(ContainSubstring("- web: running"))
		Expect(text).To(ContainSubstring("- worker: exited with code 137"))
	})

	It("returns the tail of the logs with a default and a cap on the lines", func() {
		control.logs = "listening on 3000\n"
		Expect(run(PreviewInput{Action: "logs"})).To(Equal("listening on 3000\n"))
		run(PreviewInput{Action: "logs", Lines: 20})
		run(PreviewInput{Action: "logs", Lines: 100000})
		Expect(control.logLines).To(Equal([]int{previewLogsDefaultLines, 20, previewLogsMaxLines}))

		control.logs = ""
		Expect(run(PreviewInput{Action: "logs"})).To(ContainSubstring("printed nothing"))
	})

	It("restarts the preview and says how it came back", func() {
		control.restarted = agent.PreviewStatus{State: "ready", Sites: sites}
		text := run(PreviewInput{Action: "restart"})
		Expect(control.restarts).To(Equal(1))
		Expect(text).To(HavePrefix("The preview restarted and its ready checks passed."))

		control.restarted = agent.PreviewStatus{State: "failed", Error: `ready check "up" never passed`}
		text = run(PreviewInput{Action: "restart"})
		Expect(text).To(HavePrefix("The preview did not come back."))
		Expect(text).To(ContainSubstring(`Error: ready check "up" never passed`))
	})

	It("fails a restart that could not be tried, and an unknown action", func() {
		control.restartErr = errors.New("the chat has no VM now")
		_, err := tool.Execute(ctx, &PreviewInput{Action: "restart"})
		Expect(err).To(MatchError("the chat has no VM now"))

		_, err = tool.Execute(ctx, &PreviewInput{Action: "deploy"})
		Expect(err).To(MatchError(ContainSubstring("unknown action")))
	})

	It("tells the agent where the preview is and what not to do", func() {
		text := PreviewInstructions(sites)
		Expect(text).To(ContainSubstring("web: https://web-ab12cd34.preview.example.com (guest port 3000)"))
		Expect(text).To(ContainSubstring("Do not start a server of your own on these ports"))
		Expect(text).To(ContainSubstring("curl"))
		Expect(text).To(ContainSubstring("preview tool"))
	})
})
