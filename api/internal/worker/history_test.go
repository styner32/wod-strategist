package worker

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// ── parseSessionScore ──────────────────────────────────────────────────────────

var _ = Describe("parseSessionScore", func() {
	It("extracts valid score JSON from a ```score block", func() {
		input := `분석 완료.

` + "```score\n" + `{"overall":74,"form":68,"intensity":82,"consistency":72,"movements":{"Snatch":{"form":65,"intensity":80}},"summary":"스내치 풀 익스텐션이 개선되었습니다."}
` + "```"

		got := parseSessionScore(input)
		Expect(got).NotTo(Equal("{}"))
		Expect(got).To(ContainSubstring("74"))
		Expect(got).To(ContainSubstring("Snatch"))
	})

	It("returns {} when no score block is present", func() {
		got := parseSessionScore("분석만 있고 점수 블록 없음.")
		Expect(got).To(Equal("{}"))
	})

	It("returns {} for malformed JSON inside a score block", func() {
		got := parseSessionScore("```score\n{not valid json}\n```")
		Expect(got).To(Equal("{}"))
	})

	It("parses valid JSON with all-zero scores", func() {
		// A valid JSON with all-zero values still parses (zero is a valid score)
		input := "```score\n{\"overall\":0,\"form\":0,\"intensity\":0,\"consistency\":0,\"movements\":{},\"summary\":\"\"}\n```"
		got := parseSessionScore(input)
		// Should parse successfully and return the zero-score JSON
		Expect(got).NotTo(Equal("{}"))
	})

	It("removes non-exercise and unknown entries from movement scores", func() {
		input := "```score\n" +
			`{"overall":70,"form":70,"intensity":70,"consistency":70,"movements":{"Pull-up":{"form":70,"intensity":80},"Walking":{"form":20,"intensity":90},"Rest":{"form":0,"intensity":0},"Unknown":{"form":50,"intensity":50}},"summary":"요약"}` +
			"\n```"

		got := parseSessionScore(input)
		Expect(got).To(ContainSubstring("Pull-up"))
		Expect(got).NotTo(ContainSubstring("Walking"))
		Expect(got).NotTo(ContainSubstring("Rest"))
		Expect(got).NotTo(ContainSubstring("Unknown"))
	})
})

// ── buildHistoryContext (nil-safe checks) ─────────────────────────────────────

var _ = Describe("buildHistoryContext", func() {
	It("returns empty string when DB is nil", func() {
		w := &Worker{DB: nil}
		Expect(w.buildHistoryContext(1, 5)).To(BeEmpty())
	})

	It("returns empty string when profileID is 0", func() {
		w := &Worker{DB: nil}
		Expect(w.buildHistoryContext(0, 5)).To(BeEmpty())
	})
})
