package tomlstore_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
	"github.com/aholstenson/kvarn/internal/config/model/tomlstore"
)

var _ = Describe("Model TomlStore", func() {
	var (
		ctx    context.Context
		tmpDir string
		path   string
		store  *tomlstore.Store
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "model-store-test-*")
		Expect(err).NotTo(HaveOccurred())
		path = filepath.Join(tmpDir, "agents.toml")
		store = tomlstore.New(path)
	})

	AfterEach(func() {
		os.RemoveAll(tmpDir)
	})

	It("returns empty maps when the file does not exist", func() {
		all, err := store.All(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(BeEmpty())

		d, err := store.Defaults(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.MaxCostUSD).To(BeNil())
		Expect(d.Jobs).To(BeNil())
	})

	It("surfaces a parse error from All rather than silently returning empty", func() {
		Expect(os.WriteFile(path, []byte("not = valid = toml"), 0o644)).To(Succeed())

		_, err := store.All(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("parse "))
	})

	It("surfaces a parse error from Defaults rather than silently returning empty", func() {
		Expect(os.WriteFile(path, []byte("not = valid = toml"), 0o644)).To(Succeed())

		_, err := store.Defaults(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("parse "))
	})

	It("round-trips the [defaults] block including per-job overrides", func() {
		content := `[defaults]
max_cost_usd          = 5.0
warn_threshold        = 0.8
report_cost_on_pr     = true
max_validation_retries = 3

[defaults.jobs.implement]
max_cost_usd = 25.0
max_validation_retries = 1
`
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())

		d, err := store.Defaults(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.MaxCostUSD).NotTo(BeNil())
		Expect(*d.MaxCostUSD).To(Equal(5.0))
		Expect(d.WarnThreshold).NotTo(BeNil())
		Expect(*d.WarnThreshold).To(Equal(0.8))
		Expect(d.ReportCostOnPR).NotTo(BeNil())
		Expect(*d.ReportCostOnPR).To(BeTrue())
		Expect(d.MaxValidationRetries).NotTo(BeNil())
		Expect(*d.MaxValidationRetries).To(Equal(3))

		Expect(d.Jobs).To(HaveKey("implement"))
		impl := d.Jobs["implement"]
		Expect(impl.MaxCostUSD).NotTo(BeNil())
		Expect(*impl.MaxCostUSD).To(Equal(25.0))
		Expect(impl.MaxValidationRetries).NotTo(BeNil())
		Expect(*impl.MaxValidationRetries).To(Equal(1))
	})

	It("reads [models.<alias>] entries via All", func() {
		content := `[models.coder]
model            = "anthropic/claude-sonnet-4-6"
reasoning_effort = "medium"
max_output_tokens = 16384
`
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())

		all, err := store.All(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(HaveKey("coder"))
		entry := all["coder"]
		Expect(entry.ModelID).To(Equal("anthropic/claude-sonnet-4-6"))
		Expect(entry.ReasoningEffort).NotTo(BeNil())
		Expect(*entry.ReasoningEffort).To(Equal(llms.Effort("medium")))
		Expect(entry.MaxOutputTokens).NotTo(BeNil())
		Expect(*entry.MaxOutputTokens).To(Equal(16384))
	})

	It("reads [agents.<name>] entries via Agents", func() {
		content := `[agents.plan]
class = "coding-agent-reasoning"

[agents.explore]
model     = "openai/gpt-5"
max_steps = 40
`
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())

		agents, err := store.Agents(ctx)
		Expect(err).NotTo(HaveOccurred())

		Expect(agents).To(HaveKey("plan"))
		Expect(agents["plan"].Class).To(Equal("coding-agent-reasoning"))
		Expect(agents["plan"].ModelID).To(BeEmpty())
		Expect(agents["plan"].MaxSteps).To(BeNil())

		Expect(agents).To(HaveKey("explore"))
		Expect(agents["explore"].Class).To(BeEmpty())
		Expect(agents["explore"].ModelID).To(Equal("openai/gpt-5"))
		Expect(agents["explore"].MaxSteps).NotTo(BeNil())
		Expect(*agents["explore"].MaxSteps).To(Equal(40))
	})

	It("reads an attempt budget, including one that forbids retrying", func() {
		content := `[models.coder]
max_attempts = 1

[agents.explore]
max_attempts = 20
`
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())

		all, err := store.All(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(all["coder"].MaxAttempts).NotTo(BeNil())
		Expect(*all["coder"].MaxAttempts).To(Equal(1))

		agents, err := store.Agents(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(agents["explore"].MaxAttempts).NotTo(BeNil())
		Expect(*agents["explore"].MaxAttempts).To(Equal(20))
	})

	It("returns an empty agent map when the file defines none", func() {
		Expect(os.WriteFile(path, []byte("[models.coder]\nmodel = \"test/a\"\n"), 0o644)).To(Succeed())

		agents, err := store.Agents(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(agents).To(BeEmpty())
	})
	Describe("[defaults.interactive]", func() {
		It("reads the interactive budget apart from the job caps", func() {
			Expect(os.WriteFile(path, []byte(`
[defaults]
max_cost_usd = 5.0

[defaults.interactive]
max_cost_usd           = 20.0
max_turn_cost_usd      = 5.0
max_cost_ceiling_usd   = 80.0
max_validation_retries = 2
`), 0o644)).To(Succeed())

			d, err := store.Defaults(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(d.MaxCostUSD).To(HaveValue(Equal(5.0)))
			Expect(d.Interactive.MaxCostUSD).To(HaveValue(Equal(20.0)))
			Expect(d.Interactive.MaxTurnCostUSD).To(HaveValue(Equal(5.0)))
			Expect(d.Interactive.MaxCostCeilingUSD).To(HaveValue(Equal(80.0)))
			Expect(d.Interactive.MaxValidationRetries).To(HaveValue(Equal(2)))
		})

		It("leaves every key nil when the block is absent", func() {
			Expect(os.WriteFile(path, []byte("[defaults]\nmax_cost_usd = 5.0\n"), 0o644)).To(Succeed())
			d, err := store.Defaults(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(d.Interactive).To(Equal(modelcfg.InteractiveDefaults{}))
		})

		DescribeTable("refuses values that cannot work",
			func(block, want string) {
				Expect(os.WriteFile(path, []byte("[defaults.interactive]\n"+block), 0o644)).To(Succeed())
				_, err := store.Defaults(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("[defaults.interactive]"))
				Expect(err.Error()).To(ContainSubstring(want))
			},
			Entry("a zero session total", "max_cost_usd = 0.0\n", "max_cost_usd must be a positive number"),
			Entry("a negative turn cap", "max_turn_cost_usd = -1.0\n", "max_turn_cost_usd must be a positive number"),
			Entry("a negative retry count", "max_validation_retries = -1\n", "max_validation_retries must not be negative"),
			Entry("a turn cap above the session total", "max_cost_usd = 5.0\nmax_turn_cost_usd = 6.0\n", "must not be greater than max_cost_usd"),
			Entry("a ceiling below the session total", "max_cost_usd = 5.0\nmax_cost_ceiling_usd = 4.0\n", "must not be less than max_cost_usd"),
		)
	})
})
