package coding

import (
	"context"

	llms "github.com/aholstenson/llms-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	modelcfg "github.com/aholstenson/kvarn/internal/config/model"
)

// namedModel is a model that only carries a name, so a spec can tell which
// slot a lookup returned.
type namedModel struct{ name string }

func (namedModel) GenerateContent(context.Context, ...llms.GenerateOption) (llms.Result, error) {
	return nil, nil
}

var _ = Describe("parentModel", func() {
	main := namedModel{"main"}
	chat := namedModel{"chat"}
	models := Models{
		Classes:      map[string]llms.Model{ModelMain: main},
		ClassConfigs: map[string]modelcfg.Entry{ModelMain: {ModelID: "main", MaxSteps: 1}},
		Agents:       map[string]llms.Model{InteractiveAgentName: chat},
		AgentConfigs: map[string]modelcfg.Entry{InteractiveAgentName: {ModelID: "chat", MaxSteps: 2}},
	}

	It("gives an interactive conversation the interactive slot", func() {
		m, cfg := models.parentModel(true)
		Expect(m).To(Equal(llms.Model(chat)))
		Expect(cfg.ModelID).To(Equal("chat"))
	})

	It("gives a job the main class", func() {
		m, cfg := models.parentModel(false)
		Expect(m).To(Equal(llms.Model(main)))
		Expect(cfg.ModelID).To(Equal("main"))
	})

	It("falls back to the main class when the slot is missing", func() {
		bare := Models{Classes: models.Classes, ClassConfigs: models.ClassConfigs}
		m, _ := bare.parentModel(true)
		Expect(m).To(Equal(llms.Model(main)))
	})
})
