package coding_test

import (
	"context"
	"errors"
	"reflect"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
)

// optionField applies opts to a fresh options value and returns the field
// called name. llms-go keeps its options struct private, so a test double that
// plays the provider has no other way to reach the callbacks it must call.
func optionField[T any](opts []llms.GenerateOption, name string) T {
	var zero T
	if len(opts) == 0 {
		return zero
	}
	target := reflect.New(reflect.TypeOf(opts[0]).In(0).Elem())
	for _, opt := range opts {
		out := reflect.ValueOf(opt).Call([]reflect.Value{target})
		if !out[0].IsNil() {
			panic(out[0].Interface())
		}
	}
	v, _ := target.Elem().FieldByName(name).Interface().(T)
	return v
}

// fakeModel is a minimal llms.Model implementation for testing spawn_agent.
type fakeModel struct {
	generate func(ctx context.Context, opts ...llms.GenerateOption) (llms.Result, error)
}

func (f *fakeModel) GenerateContent(ctx context.Context, opts ...llms.GenerateOption) (llms.Result, error) {
	if f.generate != nil {
		return f.generate(ctx, opts...)
	}
	return llms.TextResult{Text: "ok"}, nil
}

// sessionTrackingRunner is a mockRunner that records CreateSession/CloseSession calls.
type sessionTrackingRunner struct {
	mockRunner
	createCalls []*v1.CreateSessionRequest
	closeCalls  []*v1.CloseSessionRequest
	nextSession string
}

func (s *sessionTrackingRunner) CreateSession(_ context.Context, req *v1.CreateSessionRequest) (*v1.CreateSessionResponse, error) {
	s.createCalls = append(s.createCalls, req)
	id := s.nextSession
	if id == "" {
		id = "sub-session"
	}
	return &v1.CreateSessionResponse{SessionId: id}, nil
}

func (s *sessionTrackingRunner) CloseSession(_ context.Context, req *v1.CloseSessionRequest) (*v1.CloseSessionResponse, error) {
	s.closeCalls = append(s.closeCalls, req)
	return &v1.CloseSessionResponse{}, nil
}

var _ = Describe("spawn_agent", func() {
	var (
		runner *sessionTrackingRunner
		ctx    context.Context
	)

	BeforeEach(func() {
		runner = &sessionTrackingRunner{}
		ctx = context.Background()
	})

	buildToolkit := func(model llms.Model, subs coding.SubAgents) *coding.CodingToolkit {
		models := make(map[string]llms.Model, len(subs))
		for name := range subs {
			models[name] = model
		}
		return coding.NewCodingToolkitWithOpts(coding.CodingToolkitOpts{
			Runner:      runner,
			WorkingDir:  "/home/kvarn/workspace",
			SessionID:   "parent-session",
			AgentModels: models,
			SubAgents:   subs,
		})
	}

	findSpawnTool := func(tk *coding.CodingToolkit) llms.ToolDef {
		for _, t := range tk.Tools() {
			if t.Name() == "spawn_agent" {
				return t
			}
		}
		return nil
	}

	It("is not registered when no sub-agents are configured", func() {
		tk := coding.NewCodingToolkit(runner, "/home/kvarn/workspace", "sess", nil)
		Expect(findSpawnTool(tk)).To(BeNil())
	})

	It("is not registered when no models are configured", func() {
		tk := coding.NewCodingToolkitWithOpts(coding.CodingToolkitOpts{
			Runner:     runner,
			WorkingDir: "/home/kvarn/workspace",
			SessionID:  "sess",
			SubAgents:  coding.SubAgents{coding.Explore.Name: coding.Explore},
		})
		Expect(findSpawnTool(tk)).To(BeNil())
	})

	It("returns an error for an unknown sub-agent name without creating a session", func() {
		tk := buildToolkit(&fakeModel{}, coding.SubAgents{coding.Explore.Name: coding.Explore})
		tool := findSpawnTool(tk)
		Expect(tool).NotTo(BeNil())

		_, err := tool.Execute(ctx, &coding.SpawnAgentInput{Name: "ghost", Prompt: "go"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unknown sub-agent"))
		Expect(runner.createCalls).To(BeEmpty())
		Expect(runner.closeCalls).To(BeEmpty())
	})

	It("creates a session, invokes the model, and returns the text", func() {
		called := false
		var capturedScope llms.StreamScope
		var capturedHasScope bool
		model := &fakeModel{
			generate: func(ctx context.Context, _ ...llms.GenerateOption) (llms.Result, error) {
				called = true
				capturedScope, capturedHasScope = llms.GetStreamScope(ctx)
				return llms.TextResult{Text: "explored"}, nil
			},
		}
		runner.nextSession = "fresh-sub"

		tk := buildToolkit(model, coding.SubAgents{coding.Explore.Name: coding.Explore})
		tool := findSpawnTool(tk)

		result, err := tool.Execute(ctx, &coding.SpawnAgentInput{
			Name:   coding.Explore.Name,
			Prompt: "find the entry point",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(called).To(BeTrue())

		Expect(runner.createCalls).To(HaveLen(1))
		Expect(runner.createCalls[0].WorkingDir).To(Equal("/home/kvarn/workspace"))
		Expect(runner.closeCalls).To(HaveLen(1))
		Expect(runner.closeCalls[0].SessionId).To(Equal("fresh-sub"))

		Expect(capturedHasScope).To(BeTrue())
		Expect(capturedScope.AgentID).To(Equal(coding.Explore.Name + "#1"))
		Expect(capturedScope.RunID).NotTo(BeEmpty())

		out := result.(*coding.SpawnAgentOutput)
		Expect(out.Text).To(Equal("explored"))
	})

	Describe("the read-only state of the parent", func() {
		// spawnGeneral runs the general-purpose sub-agent through the
		// spawn_agent tool from the given toolset and returns the names of
		// the tools the sub-agent was given.
		spawnGeneral := func(readOnly bool) map[string]bool {
			names := map[string]bool{}
			model := &fakeModel{
				generate: func(_ context.Context, opts ...llms.GenerateOption) (llms.Result, error) {
					for _, t := range optionField[[]llms.ToolDef](opts, "Tools") {
						names[t.Name()] = true
					}
					return llms.TextResult{Text: "done"}, nil
				},
			}
			tk := buildToolkit(model, coding.SubAgents{coding.General.Name: coding.General})
			tools := tk.Tools()
			if readOnly {
				tools = tk.ReadOnlyTools()
			}
			var spawn llms.ToolDef
			for _, t := range tools {
				if t.Name() == "spawn_agent" {
					spawn = t
				}
			}
			Expect(spawn).NotTo(BeNil())
			_, err := spawn.Execute(ctx, &coding.SpawnAgentInput{Name: coding.General.Name, Prompt: "go"})
			Expect(err).NotTo(HaveOccurred())
			return names
		}

		It("gives a sub-agent edit tools when the parent can edit", func() {
			names := spawnGeneral(false)
			Expect(names).To(HaveKey("edit_file"))
			Expect(names).To(HaveKey("write_file"))
		})

		It("keeps edit tools from a sub-agent when the parent is read-only", func() {
			names := spawnGeneral(true)
			Expect(names).To(HaveKey("exec_command"))
			Expect(names).NotTo(HaveKey("edit_file"))
			Expect(names).NotTo(HaveKey("write_file"))
		})

		It("refuses to spawn a sub-agent that edits when the parent is read-only", func() {
			called := false
			model := &fakeModel{
				generate: func(context.Context, ...llms.GenerateOption) (llms.Result, error) {
					called = true
					return llms.TextResult{Text: "done"}, nil
				},
			}
			tk := buildToolkit(model, coding.SubAgents{coding.Worker.Name: coding.Worker})
			var spawn llms.ToolDef
			for _, t := range tk.ReadOnlyTools() {
				if t.Name() == "spawn_agent" {
					spawn = t
				}
			}
			Expect(spawn).NotTo(BeNil())

			_, err := spawn.Execute(ctx, &coding.SpawnAgentInput{Name: coding.Worker.Name, Prompt: "go"})
			Expect(err).To(MatchError(ContainSubstring("read-only")))
			Expect(called).To(BeFalse())
			Expect(runner.createCalls).To(BeEmpty())
		})
	})

	It("numbers the runs of each sub-agent separately", func() {
		var ids []string
		model := &fakeModel{
			generate: func(ctx context.Context, _ ...llms.GenerateOption) (llms.Result, error) {
				scope, _ := llms.GetStreamScope(ctx)
				ids = append(ids, scope.AgentID)
				return llms.TextResult{Text: "ok"}, nil
			},
		}
		tk := buildToolkit(model, coding.SubAgents{
			coding.Explore.Name: coding.Explore,
			coding.Plan.Name:    coding.Plan,
		})
		tool := findSpawnTool(tk)

		for _, name := range []string{coding.Explore.Name, coding.Explore.Name, coding.Plan.Name} {
			_, err := tool.Execute(ctx, &coding.SpawnAgentInput{Name: name, Prompt: "go"})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(ids).To(Equal([]string{"explore#1", "explore#2", "plan#1"}))
	})

	Describe("progress", func() {
		var (
			lifecycle []agent.ProgressSubAgent
			streamed  []llms.StreamingEvent
			scopes    []string
			retries   []llms.RetryNotice
			progress  *coding.SubAgentProgress
		)

		BeforeEach(func() {
			lifecycle, streamed, scopes, retries = nil, nil, nil, nil
			progress = &coding.SubAgentProgress{
				Stream: func(ctx context.Context, e llms.StreamingEvent) error {
					scope, _ := llms.GetStreamScope(ctx)
					scopes = append(scopes, scope.AgentID)
					streamed = append(streamed, e)
					return nil
				},
				Retry: func(_ context.Context, n llms.RetryNotice) {
					retries = append(retries, n)
				},
				Lifecycle: func(e agent.ProgressSubAgent) {
					lifecycle = append(lifecycle, e)
				},
			}
		})

		withProgress := func(model llms.Model) llms.ToolDef {
			return findSpawnTool(coding.NewCodingToolkitWithOpts(coding.CodingToolkitOpts{
				Runner:       runner,
				WorkingDir:   "/home/kvarn/workspace",
				SessionID:    "parent-session",
				AgentModels:  map[string]llms.Model{coding.Explore.Name: model},
				AgentConfigs: map[string]modelcfg.Entry{coding.Explore.Name: {ModelID: "test/fast"}},
				SubAgents:    coding.SubAgents{coding.Explore.Name: coding.Explore},
				Progress:     progress,
			}))
		}

		It("reports the start, every event and the end of a run", func() {
			model := &fakeModel{
				generate: func(ctx context.Context, opts ...llms.GenerateOption) (llms.Result, error) {
					// Plays the part of the provider: two model calls, with
					// one failed attempt before the second.
					stream := optionField[llms.StreamingFunc](opts, "StreamingFunc")
					notify := optionField[llms.RetryNotifyFunc](opts, "RetryNotify")
					Expect(stream).NotTo(BeNil())
					Expect(notify).NotTo(BeNil())
					Expect(stream(ctx, llms.StreamingEventMessageStart{})).To(Succeed())
					Expect(stream(ctx, llms.StreamingEventMessageEnd{})).To(Succeed())
					notify(ctx, llms.RetryNotice{Attempt: 1, MaxAttempts: 10})
					Expect(stream(ctx, llms.StreamingEventMessageStart{})).To(Succeed())
					Expect(stream(ctx, llms.StreamingEventMessageEnd{Final: true})).To(Succeed())
					return llms.TextResult{Text: "found it"}, nil
				},
			}

			_, err := withProgress(model).Execute(ctx, &coding.SpawnAgentInput{
				Name:        coding.Explore.Name,
				Description: "Find the entry point",
				Prompt:      "find the entry point",
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(lifecycle).To(HaveLen(2))
			Expect(lifecycle[0]).To(Equal(agent.ProgressSubAgent{
				AgentID:     "explore#1",
				Name:        coding.Explore.Name,
				Description: "Find the entry point",
				Phase:       agent.SubAgentStarted,
				Model:       "test/fast",
			}))
			Expect(lifecycle[1].Phase).To(Equal(agent.SubAgentFinished))
			Expect(lifecycle[1].AgentID).To(Equal("explore#1"))
			Expect(lifecycle[1].Steps).To(Equal(2))
			Expect(lifecycle[1].Error).To(BeEmpty())

			Expect(streamed).To(HaveLen(4))
			Expect(scopes).To(HaveEach("explore#1"))
			Expect(retries).To(HaveLen(1))
		})

		It("reports a run that fails with its error", func() {
			model := &fakeModel{
				generate: func(_ context.Context, _ ...llms.GenerateOption) (llms.Result, error) {
					return nil, errors.New("provider unavailable")
				},
			}

			_, err := withProgress(model).Execute(ctx, &coding.SpawnAgentInput{Name: coding.Explore.Name, Prompt: "go"})
			Expect(err).To(HaveOccurred())

			Expect(lifecycle).To(HaveLen(2))
			Expect(lifecycle[1].Phase).To(Equal(agent.SubAgentFinished))
			Expect(lifecycle[1].Error).To(Equal("provider unavailable"))
		})
	})

	It("routes each sub-agent to the model resolved for it", func() {
		var planCalls, exploreCalls int
		planModel := &fakeModel{
			generate: func(_ context.Context, _ ...llms.GenerateOption) (llms.Result, error) {
				planCalls++
				return llms.TextResult{Text: "plan"}, nil
			},
		}
		exploreModel := &fakeModel{
			generate: func(_ context.Context, _ ...llms.GenerateOption) (llms.Result, error) {
				exploreCalls++
				return llms.TextResult{Text: "explore"}, nil
			},
		}

		tk := coding.NewCodingToolkitWithOpts(coding.CodingToolkitOpts{
			Runner:     runner,
			WorkingDir: "/home/kvarn/workspace",
			SessionID:  "parent-session",
			AgentModels: map[string]llms.Model{
				coding.Explore.Name: exploreModel,
				coding.Plan.Name:    planModel,
			},
			SubAgents: coding.SubAgents{
				coding.Explore.Name: coding.Explore,
				coding.Plan.Name:    coding.Plan,
			},
		})
		tool := findSpawnTool(tk)
		Expect(tool).NotTo(BeNil())

		_, err := tool.Execute(ctx, &coding.SpawnAgentInput{Name: coding.Explore.Name, Prompt: "explore"})
		Expect(err).NotTo(HaveOccurred())
		_, err = tool.Execute(ctx, &coding.SpawnAgentInput{Name: coding.Plan.Name, Prompt: "plan"})
		Expect(err).NotTo(HaveOccurred())

		Expect(exploreCalls).To(Equal(1))
		Expect(planCalls).To(Equal(1))
	})

	It("errors when the sub-agent has no resolved model", func() {
		tk := coding.NewCodingToolkitWithOpts(coding.CodingToolkitOpts{
			Runner:     runner,
			WorkingDir: "/home/kvarn/workspace",
			SessionID:  "parent-session",
			AgentModels: map[string]llms.Model{
				coding.Plan.Name: &fakeModel{},
				// Explore intentionally missing.
			},
			SubAgents: coding.SubAgents{
				coding.Explore.Name: coding.Explore,
				coding.Plan.Name:    coding.Plan,
			},
		})
		tool := findSpawnTool(tk)
		Expect(tool).NotTo(BeNil())

		_, err := tool.Execute(ctx, &coding.SpawnAgentInput{Name: coding.Explore.Name, Prompt: "explore"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(coding.Explore.Name))
		Expect(runner.createCalls).To(BeEmpty())
	})

	It("closes the session even when the model returns an error", func() {
		model := &fakeModel{
			generate: func(_ context.Context, _ ...llms.GenerateOption) (llms.Result, error) {
				return nil, errors.New("model blew up")
			},
		}
		tk := buildToolkit(model, coding.SubAgents{coding.Plan.Name: coding.Plan})
		tool := findSpawnTool(tk)

		_, err := tool.Execute(ctx, &coding.SpawnAgentInput{
			Name:   coding.Plan.Name,
			Prompt: "plan it",
		})
		Expect(err).To(HaveOccurred())
		Expect(runner.createCalls).To(HaveLen(1))
		Expect(runner.closeCalls).To(HaveLen(1))
	})
})

var _ = Describe("Mode", func() {
	It("ModeImplement reports its name", func() {
		Expect(coding.ModeImplement.ModeName()).To(Equal("implement"))
	})

	It("includes sub-agent list in the system prompt when sub-agents are provided", func() {
		subs := coding.SubAgents{
			coding.Explore.Name: coding.Explore,
			coding.Plan.Name:    coding.Plan,
		}
		prompt := coding.ModeImplement.SystemPrompt("proj", "url", "main", nil, subs, forgeconfig.Content{})
		Expect(prompt).To(ContainSubstring("<available_sub_agents>"))
		Expect(prompt).To(ContainSubstring(coding.Explore.Name))
		Expect(prompt).To(ContainSubstring(coding.Plan.Name))
	})

	It("omits sub-agent section when no sub-agents are provided", func() {
		prompt := coding.ModeImplement.SystemPrompt("proj", "url", "main", nil, nil, forgeconfig.Content{})
		Expect(prompt).NotTo(ContainSubstring("<available_sub_agents>"))
	})

	It("identifies the agent as Kvarn in the opening line", func() {
		prompt := coding.ModeImplement.SystemPrompt("proj", "url", "main", nil, nil, forgeconfig.Content{})
		Expect(prompt).To(ContainSubstring("You are Kvarn, an autonomous coding agent"))
	})

	It("includes the shared operating principles in write and read-only modes", func() {
		write := coding.ModeImplement.SystemPrompt("proj", "url", "main", nil, nil, forgeconfig.Content{})
		readOnly := coding.ModeReview.SystemPrompt("proj", "url", "main", nil, nil, forgeconfig.Content{})
		Expect(write).To(ContainSubstring("## Operating principles"))
		Expect(readOnly).To(ContainSubstring("## Operating principles"))
	})
})

var _ = Describe("Model classes", func() {
	It("backs every class a built-in sub-agent names", func() {
		models := coding.DefaultModels()
		for name, sub := range coding.BuiltinSubAgents() {
			Expect(models).To(HaveKey(string(sub.Class)), "sub-agent %s names an unconfigured class", name)
		}
	})

	It("reports the class each built-in sub-agent, the validator and the interactive parent runs on", func() {
		Expect(coding.DefaultAgentClasses()).To(Equal(map[string]string{
			coding.Explore.Name:         string(coding.ClassFast),
			coding.Plan.Name:            string(coding.ClassReasoning),
			coding.General.Name:         string(coding.ClassBalanced),
			coding.Worker.Name:          string(coding.ClassFast),
			coding.ValidatorAgentName:   string(coding.ClassReasoning),
			coding.InteractiveAgentName: string(coding.ClassBalanced),
		}))
	})

	It("does not let the coding agent spawn the interactive parent", func() {
		Expect(coding.BuiltinSubAgents()).NotTo(HaveKey(coding.InteractiveAgentName))
	})

	It("does not let the coding agent spawn the validator", func() {
		Expect(coding.BuiltinSubAgents()).NotTo(HaveKey(coding.ValidatorAgentName))
	})

	It("gives every class a model so an unconfigured tier cannot resolve to nothing", func() {
		for alias, entry := range coding.DefaultModels() {
			Expect(entry.ModelID).NotTo(BeEmpty(), "class %s has no model", alias)
		}
	})
})

var _ = Describe("SubAgent definitions", func() {
	It("Explore exposes read-only tools", func() {
		deps := coding.SubAgentDeps{
			Runner:     &mockRunner{},
			WorkingDir: "/home/kvarn/workspace",
			SessionID:  "sub-sess",
		}
		names := map[string]bool{}
		for _, t := range coding.Explore.Tools(deps) {
			names[t.Name()] = true
		}
		Expect(names).To(HaveKey("read_file"))
		Expect(names).To(HaveKey("list_files"))
		Expect(names).To(HaveKey("search_files"))
		Expect(names).NotTo(HaveKey("exec_command"))
		Expect(names).NotTo(HaveKey("edit_file"))
		Expect(names).NotTo(HaveKey("write_file"))
		Expect(names).NotTo(HaveKey("spawn_agent"))
	})

	It("Plan exposes read-only tools", func() {
		deps := coding.SubAgentDeps{
			Runner:     &mockRunner{},
			WorkingDir: "/home/kvarn/workspace",
			SessionID:  "sub-sess",
		}
		names := map[string]bool{}
		for _, t := range coding.Plan.Tools(deps) {
			names[t.Name()] = true
		}
		Expect(names).To(HaveKey("read_file"))
		Expect(names).To(HaveKey("list_files"))
		Expect(names).To(HaveKey("search_files"))
		Expect(names).NotTo(HaveKey("write_file"))
	})

	Describe("General", func() {
		toolNames := func(readOnly bool) map[string]bool {
			deps := coding.SubAgentDeps{
				Runner:     &mockRunner{},
				WorkingDir: "/home/kvarn/workspace",
				SessionID:  "sub-sess",
				ReadOnly:   readOnly,
			}
			names := map[string]bool{}
			for _, t := range coding.General.Tools(deps) {
				names[t.Name()] = true
			}
			return names
		}

		It("exposes the shell and the edit tools", func() {
			names := toolNames(false)
			Expect(names).To(HaveKey("exec_command"))
			Expect(names).To(HaveKey("read_file"))
			Expect(names).To(HaveKey("search_files"))
			Expect(names).To(HaveKey("edit_file"))
			Expect(names).To(HaveKey("write_file"))
		})

		It("leaves out the edit tools in a read-only run", func() {
			names := toolNames(true)
			Expect(names).To(HaveKey("exec_command"))
			Expect(names).To(HaveKey("read_file"))
			Expect(names).NotTo(HaveKey("edit_file"))
			Expect(names).NotTo(HaveKey("write_file"))
		})

		It("cannot spawn sub-agents or merge", func() {
			for _, readOnly := range []bool{false, true} {
				names := toolNames(readOnly)
				Expect(names).NotTo(HaveKey("spawn_agent"))
				Expect(names).NotTo(HaveKey("merge_branch"))
				Expect(names).NotTo(HaveKey("finish_merge"))
			}
		})

		It("is registered as a built-in sub-agent", func() {
			Expect(coding.BuiltinSubAgents()).To(HaveKeyWithValue(coding.General.Name, coding.General))
		})
	})

	Describe("Worker", func() {
		toolNames := func(readOnly bool) map[string]bool {
			deps := coding.SubAgentDeps{
				Runner:     &mockRunner{},
				WorkingDir: "/home/kvarn/workspace",
				SessionID:  "sub-sess",
				ReadOnly:   readOnly,
			}
			names := map[string]bool{}
			for _, t := range coding.Worker.Tools(deps) {
				names[t.Name()] = true
			}
			return names
		}

		It("runs on the fast class", func() {
			Expect(coding.Worker.Class).To(Equal(coding.ClassFast))
		})

		It("exposes the shell and the edit tools", func() {
			names := toolNames(false)
			Expect(names).To(HaveKey("exec_command"))
			Expect(names).To(HaveKey("read_file"))
			Expect(names).To(HaveKey("edit_file"))
			Expect(names).To(HaveKey("write_file"))
		})

		It("leaves out the edit tools in a read-only run", func() {
			names := toolNames(true)
			Expect(names).NotTo(HaveKey("edit_file"))
			Expect(names).NotTo(HaveKey("write_file"))
		})

		It("cannot spawn sub-agents or merge", func() {
			names := toolNames(false)
			Expect(names).NotTo(HaveKey("spawn_agent"))
			Expect(names).NotTo(HaveKey("merge_branch"))
			Expect(names).NotTo(HaveKey("finish_merge"))
		})

		It("is registered as a built-in sub-agent", func() {
			Expect(coding.BuiltinSubAgents()).To(HaveKeyWithValue(coding.Worker.Name, coding.Worker))
		})
	})

	Describe("the sub-agents of a read-only run", func() {
		It("leaves out every sub-agent that edits and keeps the rest", func() {
			readOnly := coding.BuiltinSubAgents().ReadOnly()
			Expect(readOnly).NotTo(HaveKey(coding.Worker.Name))
			Expect(readOnly).To(HaveKey(coding.Explore.Name))
			Expect(readOnly).To(HaveKey(coding.Plan.Name))
			Expect(readOnly).To(HaveKey(coding.General.Name))
		})
	})

	Describe("the worker guidance in the parent prompt", func() {
		It("is present when the worker is offered", func() {
			prompt := coding.ModeImplement.SystemPrompt("proj", "url", "main", nil, coding.BuiltinSubAgents(), forgeconfig.Content{})
			Expect(prompt).To(ContainSubstring("give it to the worker sub-agent"))
			Expect(prompt).To(ContainSubstring("Treat a worker's report as a claim"))
		})

		It("is absent when the worker is not offered", func() {
			prompt := coding.ModeReview.SystemPrompt("proj", "url", "main", nil, coding.BuiltinSubAgents().ReadOnly(), forgeconfig.Content{})
			Expect(prompt).To(ContainSubstring("<available_sub_agents>"))
			Expect(prompt).NotTo(ContainSubstring("worker"))
		})
	})

	It("bounds sub-agent tool results too", func() {
		runner := &mockRunner{
			readFileFunc: func(_ context.Context, _ *v1.ReadFileRequest) (*v1.ReadFileResponse, error) {
				lines := make([]*v1.TaggedLine, 0, 2000)
				for i := range 2000 {
					lines = append(lines, &v1.TaggedLine{
						Line: int32(i + 1), Hash: "cedar", Content: strings.Repeat("x", 500),
					})
				}
				return &v1.ReadFileResponse{Version: "v1", TotalLines: 2000, Lines: lines}, nil
			},
		}
		deps := coding.SubAgentDeps{
			Runner:     runner,
			WorkingDir: "/home/kvarn/workspace",
			SessionID:  "sub-sess",
		}

		var readFile llms.ToolDef
		for _, t := range coding.Explore.Tools(deps) {
			if t.Name() == "read_file" {
				readFile = t
			}
		}
		Expect(readFile).NotTo(BeNil())

		result, err := readFile.Execute(context.Background(), &coding.ReadFileInput{Path: "generated.go"})
		Expect(err).NotTo(HaveOccurred())

		rendered := readFile.Render(result)
		Expect(len(rendered.Text)).To(BeNumerically("<", 160*1024))
		Expect(rendered.Text).To(ContainSubstring("of this result omitted"))
	})
})
