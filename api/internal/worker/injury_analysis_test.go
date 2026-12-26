package worker

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
)

var _ = Describe("buildInjuryAnalysisPrompt", func() {
	var w *Worker

	BeforeEach(func() {
		w = &Worker{logger: zap.NewNop()}
	})

	It("includes focus timestamps when provided", func() {
		prompt := w.buildInjuryAnalysisPrompt(InjuryAnalysisPayload{
			Injuries:        []string{"Knee"},
			FocusTimestamps: `[{"start":"0:32","end":"0:45","reason":"무릎 내전"}]`,
		})

		Expect(prompt).To(ContainSubstring("부상 부위 집중 분석"))
		Expect(prompt).To(ContainSubstring("집중 분석 구간 (Focus Timestamps)"))
		Expect(prompt).To(ContainSubstring("0:32"))
		Expect(prompt).To(ContainSubstring("Knee"))
	})

	It("uses fallback text when timestamps are empty", func() {
		prompt := w.buildInjuryAnalysisPrompt(InjuryAnalysisPayload{
			Injuries:        []string{"Shoulder"},
			FocusTimestamps: "",
		})

		Expect(prompt).To(ContainSubstring("타임스탬프가 제공되지 않았습니다"))
		Expect(prompt).To(ContainSubstring("Shoulder"))
	})
})
