package worker

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/gemini"
)

var _ = Describe("reanalysis model selection", func() {
	DescribeTable("resolves explicit models and defaults to Carbon", func(raw, expected string) {
		Expect(resolveReanalysisModelWithDefault(raw, gemini.ModelCarbon4)).To(Equal(expected))
	},
		Entry("Carbon ID", "gemini-4-carbon", gemini.ModelCarbon4),
		Entry("Carbon alias", "carbon", gemini.ModelCarbon4),
		Entry("Carbon version alias", "carbon4", gemini.ModelCarbon4),
		Entry("case and whitespace", " Gemini-4-Carbon ", gemini.ModelCarbon4),
		Entry("Hydrogen ID", "gemini-4-hydrogen", gemini.ModelHydrogen4),
		Entry("Hydrogen alias", "hydrogen", gemini.ModelHydrogen4),
		Entry("Hydrogen version alias", "hydrogen4", gemini.ModelHydrogen4),
		Entry("Helium ID", "gemini-helium", gemini.ModelHelium),
		Entry("Helium alias", " Helium ", gemini.ModelHelium),
		Entry("unknown numbered Helium ID defaults to Carbon", "gemini-4-helium", gemini.ModelCarbon4),
		Entry("Neon ID", "gemini-4-neon", gemini.ModelNeon4),
		Entry("Neon alias", "neon", gemini.ModelNeon4),
		Entry("Neon version alias", "neon4", gemini.ModelNeon4),
		Entry("empty defaults to Carbon", "", gemini.ModelCarbon4),
		Entry("unknown model defaults to Carbon", "unknown", gemini.ModelCarbon4),
	)
	It("uses the configured default when a web request omits or specifies an unknown model", func() {
		Expect(resolveReanalysisModelWithDefault("", gemini.ModelCarbon4)).To(Equal(gemini.ModelCarbon4))
		Expect(resolveReanalysisModelWithDefault("unknown", gemini.ModelCarbon4)).To(Equal(gemini.ModelCarbon4))
		Expect(resolveReanalysisModelWithDefault("", gemini.ModelHydrogen4)).To(Equal(gemini.ModelHydrogen4))
		Expect(resolveReanalysisModelWithDefault("unknown", gemini.ModelHydrogen4)).To(Equal(gemini.ModelHydrogen4))
	})
})
