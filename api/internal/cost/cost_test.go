package cost_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/cost"
	"github.com/wod-strategist/api/internal/db"
	"time"
)

var _ = Describe("Historical Argon pricing", func() {
	sampleDate := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)

	DescribeTable("prices historical gemini-4-argon consistently across recorded dates", func(at time.Time, inputRate, outputRate float64) {
		rate := cost.GetModelRateAt(" GEMINI-4-ARGON ", at)
		Expect(rate.PromptPerMillion).To(Equal(inputRate))
		Expect(rate.CandidatePerMillion).To(Equal(outputRate))
	},
		Entry("before Dec 1", sampleDate.Add(-time.Nanosecond), 4.0, 20.0),
		Entry("on Dec 1", sampleDate, 4.0, 20.0),
		Entry("KST timestamp", time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("KST", 9*60*60)), 4.0, 20.0),
		Entry("missing date", time.Time{}, 4.0, 20.0),
	)

	It("combines historical Argon and Pro rows and counts thinking and tool tokens once", func() {
		t1 := sampleDate.Add(-time.Second)
		t2 := sampleDate
		rows := []db.TokenUsage{
			{Model: "gemini-4-argon", TaskType: "video:segment", CreatedAt: t1, PromptTokens: 1000000, CandidateTokens: 500000, TotalTokens: 2000000,
				UsageMetadata: db.NullableJSONDocument(`{"promptTokenCount":1000000,"candidatesTokenCount":500000,"thoughtsTokenCount":500000,"toolUsePromptTokenCount":250000,"cachedContentTokenCount":100000,"totalTokenCount":2250000}`)},
			{Model: "gemini-4-argon", TaskType: "video:segment", CreatedAt: t2, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
			{Model: "gemini-3.1-pro-preview", TaskType: "video:segment", CreatedAt: t2, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
		}
		// Argon row 1: 1.25M input ($5) + 1M output ($20) = $25.00; row 2: $24.00; subtotal = $49.00.
		// Historical Pro rate contributes $6.25. Total = $55.25.
		session := cost.CalculateSessionCost("session", rows)
		Expect(session.CostUSD).To(Equal(55.25))
		Expect(session.ByModel).To(HaveLen(2))
		Expect(session.ByModel[0].CostUSD).To(Equal(49.0))
		Expect(session.ThinkingTokens).To(Equal(int64(500000)))
		Expect(session.ToolUseTokens).To(Equal(int64(250000)))
		Expect(session.CachedTokens).To(Equal(int64(100000)))
		total := cost.CalculateTotalCost(rows)
		Expect(total.CostUSD).To(Equal(session.CostUSD))
		aggregate := cost.CalculateTotalCostFromAggregates([]cost.ModelTokenAggregate{
			{Model: "gemini-4-argon", PricingAt: t1, PromptTokens: 1000000, CandidateTokens: 500000, TotalTokens: 2000000, ThinkingTokens: 500000, ToolUseTokens: 250000, CachedTokens: 100000},
			{Model: "gemini-4-argon", PricingAt: t2, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
			{Model: "gemini-3.1-pro-preview", PricingAt: t2, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
		})
		Expect(aggregate).To(Equal(total))
	})
})

var _ = Describe("Gemini 4 Carbon, Neon, and Hydrogen pricing", func() {
	sampleDate := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)

	DescribeTable("prices gemini-4-carbon consistently across recorded dates", func(at time.Time, inputRate, outputRate float64) {
		rate := cost.GetModelRateAt(" GEMINI-4-CARBON ", at)
		Expect(rate.PromptPerMillion).To(Equal(inputRate))
		Expect(rate.CandidatePerMillion).To(Equal(outputRate))
	},
		Entry("before Dec 1", sampleDate.Add(-time.Nanosecond), 4.0, 20.0),
		Entry("on Dec 1", sampleDate, 4.0, 20.0),
		Entry("KST timestamp", time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("KST", 9*60*60)), 4.0, 20.0),
		Entry("missing date", time.Time{}, 4.0, 20.0),
	)

	It("returns $1.50/$7.50 for gemini-4-hydrogen", func() {
		rate := cost.GetModelRate("gemini-4-hydrogen")
		Expect(rate.PromptPerMillion).To(Equal(1.50))
		Expect(rate.CandidatePerMillion).To(Equal(7.50))

		usd, krw := cost.CalculateTokensCost("gemini-4-hydrogen", 1000000, 1000000)
		Expect(usd).To(Equal(9.00))
		Expect(krw).To(Equal(9.00 * cost.KRWPerUSD))
	})

	It("returns $3.00/$15.00 for gemini-4-neon without an introductory tier and halves for batch", func() {
		for _, at := range []time.Time{
			sampleDate.Add(-time.Second),
			sampleDate,
			{},
		} {
			rate := cost.GetModelRateAt(" GEMINI-4-NEON ", at)
			Expect(rate.PromptPerMillion).To(Equal(3.00))
			Expect(rate.CandidatePerMillion).To(Equal(15.00))
		}

		rows := []db.TokenUsage{
			{
				Model:           "gemini-4-neon",
				TaskType:        "video:segment",
				CreatedAt:       sampleDate.Add(-time.Second),
				PromptTokens:    1000000,
				CandidateTokens: 1000000,
				TotalTokens:     2000000,
			},
			{
				Model:           "gemini-4-neon",
				TaskType:        "video:segment:batch",
				CreatedAt:       sampleDate,
				PromptTokens:    1000000,
				CandidateTokens: 1000000,
				TotalTokens:     2000000,
			},
		}
		// Standard: $3 + $15 = $18.00; Batch (50%): $9.00; Total = $27.00.
		session := cost.CalculateSessionCost("neon-pricing", rows)
		Expect(session.CostUSD).To(Equal(27.00))
		Expect(session.ByModel).To(HaveLen(1))
		Expect(session.ByModel[0].Key).To(Equal("gemini-4-neon"))
		Expect(session.ByModel[0].CostUSD).To(Equal(27.00))
	})

	It("combines Carbon, Batch 50% discount, and Hydrogen rows", func() {
		t1 := sampleDate.Add(-time.Second)
		t2 := sampleDate
		rows := []db.TokenUsage{
			{Model: "gemini-4-carbon", TaskType: "video:segment", CreatedAt: t1, PromptTokens: 1000000, CandidateTokens: 500000, TotalTokens: 2000000,
				UsageMetadata: db.NullableJSONDocument(`{"promptTokenCount":1000000,"candidatesTokenCount":500000,"thoughtsTokenCount":500000,"toolUsePromptTokenCount":250000,"cachedContentTokenCount":100000,"totalTokenCount":2250000}`)},
			{Model: "gemini-4-carbon", TaskType: "video:segment", CreatedAt: t2, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
			{Model: "gemini-4-carbon", TaskType: "video:segment:batch", CreatedAt: t2, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
			{Model: "gemini-4-hydrogen", TaskType: "video:index", CreatedAt: t1, PromptTokens: 1000000, CandidateTokens: 500000, TotalTokens: 2000000,
				UsageMetadata: db.NullableJSONDocument(`{"promptTokenCount":1000000,"candidatesTokenCount":500000,"thoughtsTokenCount":500000,"totalTokenCount":2000000}`)},
		}
		// Carbon row 1: 1.25M*$4 + 1M*$20 = $25.00
		// Carbon row 2: $4 + $20 = $24.00
		// Carbon batch: 50% of $24 = $12.00 (Carbon subtotal = $61.00)
		// Hydrogen: 1M*$1.50 + 1M*$7.50 = $9.00
		// Total = $70.00
		session := cost.CalculateSessionCost("carbon-hydrogen", rows)
		Expect(session.CostUSD).To(Equal(70.00))
		Expect(session.ByModel).To(HaveLen(2))
		Expect(session.ByModel[0].Key).To(Equal("gemini-4-carbon"))
		Expect(session.ByModel[0].CostUSD).To(Equal(61.00))
		Expect(session.ByModel[1].Key).To(Equal("gemini-4-hydrogen"))
		Expect(session.ByModel[1].CostUSD).To(Equal(9.00))

		total := cost.CalculateTotalCost(rows)
		Expect(total.CostUSD).To(Equal(70.00))
		aggregate := cost.CalculateTotalCostFromAggregates([]cost.ModelTokenAggregate{
			{Model: "gemini-4-carbon", PricingAt: t1, PromptTokens: 1000000, CandidateTokens: 500000, TotalTokens: 2000000, ThinkingTokens: 500000, ToolUseTokens: 250000, CachedTokens: 100000},
			{Model: "gemini-4-carbon", PricingAt: t2, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
			{Model: "gemini-4-carbon", PricingAt: t2, IsBatch: true, PromptTokens: 1000000, CandidateTokens: 1000000, TotalTokens: 2000000},
			{Model: "gemini-4-hydrogen", PricingAt: t1, PromptTokens: 1000000, CandidateTokens: 500000, TotalTokens: 2000000, ThinkingTokens: 500000},
		})
		Expect(aggregate).To(Equal(total))
	})
})

var _ = Describe("Cost calculation", func() {
	Describe("GetModelRate", func() {
		DescribeTable("prices Helium and its snapshots at $1.50/$7.50 per million tokens", func(model string) {
			rate := cost.GetModelRate(model)
			Expect(rate.PromptPerMillion).To(Equal(1.50))
			Expect(rate.CandidatePerMillion).To(Equal(7.50))
		},
			Entry("base model", "gemini-helium"),
			Entry("snapshot", " GEMINI-HELIUM-001 "),
		)

		It("returns correct pricing for gemini-3.8-flash", func() {
			rate := cost.GetModelRate("gemini-3.8-flash")
			Expect(rate.PromptPerMillion).To(Equal(1.50))
			Expect(rate.CandidatePerMillion).To(Equal(9.00))
		})

		It("returns correct pricing for gemini-3.5-flash-lite", func() {
			rate := cost.GetModelRate("gemini-3.5-flash-lite")
			Expect(rate.PromptPerMillion).To(Equal(0.25))
			Expect(rate.CandidatePerMillion).To(Equal(1.50))
		})

		It("returns correct pricing for gemini-3.1-pro-preview", func() {
			rate := cost.GetModelRate("gemini-3.1-pro-preview")
			Expect(rate.PromptPerMillion).To(Equal(1.25))
			Expect(rate.CandidatePerMillion).To(Equal(5.00))
		})

		It("returns default rate for unknown models", func() {
			rate := cost.GetModelRate("unknown-future-model")
			Expect(rate.PromptPerMillion).To(Equal(1.50))
			Expect(rate.CandidatePerMillion).To(Equal(9.00))
		})
	})

	Describe("CalculateTokensCost", func() {
		It("calculates costs accurately for Flash 3.8", func() {
			// 1,000,000 prompt tokens ($1.50) + 1,000,000 candidate tokens ($9.00) = $10.50
			usd, krw := cost.CalculateTokensCost("gemini-3.8-flash", 1000000, 1000000)
			Expect(usd).To(Equal(10.50))
			Expect(krw).To(Equal(10.50 * 1380.0))
		})

		It("calculates fractional token costs with proper rounding", func() {
			// 10,000 prompt: (10,000 / 1,000,000) * 1.50 = 0.015
			// 5,000 candidate: (5,000 / 1,000,000) * 9.00 = 0.045
			// total: 0.06 USD
			usd, krw := cost.CalculateTokensCost("gemini-3.8-flash", 10000, 5000)
			Expect(usd).To(Equal(0.06))
			Expect(krw).To(Equal(0.06 * 1380.0))
		})

		It("handles 0 tokens correctly", func() {
			usd, krw := cost.CalculateTokensCost("gemini-3.8-flash", 0, 0)
			Expect(usd).To(Equal(0.0))
			Expect(krw).To(Equal(0.0))
		})
	})

	Describe("CalculateSessionCost", func() {
		It("keeps prior Hydrogen costs separate from discounted Helium batch usage", func() {
			rows := []db.TokenUsage{
				{
					Model:           "gemini-4-hydrogen",
					TaskType:        "video:segment",
					PromptTokens:    1_000_000,
					CandidateTokens: 1_000_000,
					TotalTokens:     2_000_000,
				},
				{
					Model:           "gemini-helium",
					TaskType:        "video:segment:batch",
					PromptTokens:    1_000_000,
					CandidateTokens: 500_000,
					ThinkingTokens:  500_000,
					TotalTokens:     2_000_000,
				},
			}
			session := cost.CalculateSessionCost("mixed", rows)
			Expect(session.ByModel).To(HaveLen(2))
			Expect(session.ByModel[0].Key).To(Equal("gemini-4-hydrogen"))
			Expect(session.ByModel[0].CostUSD).To(Equal(9.00))
			Expect(session.ByModel[1].Key).To(Equal("gemini-helium"))
			Expect(session.ByModel[1].CostUSD).To(Equal(4.50))
			Expect(session.CostUSD).To(Equal(13.50))
			Expect(cost.CalculateTotalCost(rows).CostUSD).To(Equal(session.CostUSD))
		})

		It("keeps measured tokens per model on mixed task routes", func() {
			result := cost.CalculateSessionCost("mixed", []db.TokenUsage{
				{TaskType: "video:segment", Model: "gemini-4-carbon", TotalTokens: 200},
				{TaskType: "video:segment", Model: " GEMINI-HELIUM ", TotalTokens: 30},
				{TaskType: "video:segment", Model: "gemini-helium", TotalTokens: 12},
				{TaskType: "highlight:agentic", Model: "gemini-helium", TotalTokens: 99},
			})
			Expect(result.ByTaskType[0].ModelTokens).To(Equal(map[string]int64{
				"gemini-4-carbon": 200,
				"gemini-helium":   42,
			}))
			Expect(result.ByTaskType[1].ModelTokens).To(Equal(map[string]int64{"gemini-helium": 99}))
			Expect(result.ByModel[0].ModelTokens).To(BeNil())
		})

		It("aggregates usage and provides breakdown by task and model", func() {
			usages := []db.TokenUsage{
				{
					TaskType:        "video:index",
					Model:           "gemini-3.8-flash",
					PromptTokens:    100000,
					CandidateTokens: 10000,
					TotalTokens:     110000,
				},
				{
					TaskType:        "video:segment",
					Model:           "gemini-3.8-flash",
					PromptTokens:    200000,
					CandidateTokens: 20000,
					TotalTokens:     220000,
				},
				{
					TaskType:        "video:segment",
					Model:           "gemini-3.1-pro-preview",
					PromptTokens:    50000,
					CandidateTokens: 5000,
					TotalTokens:     55000,
				},
			}

			resp := cost.CalculateSessionCost("WOD-20260407-01JQXYZ", usages)
			Expect(resp.SessionID).To(Equal("WOD-20260407-01JQXYZ"))
			Expect(resp.PromptTokens).To(Equal(int64(350000)))
			Expect(resp.CandidateTokens).To(Equal(int64(35000)))
			Expect(resp.TotalTokens).To(Equal(int64(385000)))

			// Check breakdowns
			Expect(resp.ByTaskType).To(HaveLen(2))
			Expect(resp.ByTaskType[0].Key).To(Equal("video:index"))
			Expect(resp.ByTaskType[0].PromptTokens).To(Equal(int64(100000)))
			Expect(resp.ByTaskType[1].Key).To(Equal("video:segment"))
			Expect(resp.ByTaskType[1].PromptTokens).To(Equal(int64(250000)))

			Expect(resp.ByModel).To(HaveLen(2))
			Expect(resp.ByModel[0].Key).To(Equal("gemini-3.8-flash"))
			Expect(resp.ByModel[0].PromptTokens).To(Equal(int64(300000)))
			Expect(resp.ByModel[1].Key).To(Equal("gemini-3.1-pro-preview"))
			Expect(resp.ByModel[1].PromptTokens).To(Equal(int64(50000)))

			Expect(resp.CostUSD).To(BeNumerically(">", 0))
			Expect(resp.CostKRW).To(Equal(cost.RoundKRW(resp.CostUSD * 1380.0)))
		})

		It("handles empty usages gracefully", func() {
			resp := cost.CalculateSessionCost("empty-session", nil)
			Expect(resp.SessionID).To(Equal("empty-session"))
			Expect(resp.TotalTokens).To(Equal(int64(0)))
			Expect(resp.CostUSD).To(Equal(0.0))
			Expect(resp.CostKRW).To(Equal(0.0))
			Expect(resp.ByTaskType).To(BeEmpty())
			Expect(resp.ByModel).To(BeEmpty())
		})
	})

	Describe("CalculateTotalCost and CalculateTotalCostFromAggregates", func() {
		It("calculates cumulative totals correctly", func() {
			aggregates := []cost.ModelTokenAggregate{
				{
					Model:           "gemini-3.8-flash",
					PromptTokens:    1000000,
					CandidateTokens: 1000000,
					TotalTokens:     2000000,
				},
				{
					Model:           "gemini-3.5-flash-lite",
					PromptTokens:    1000000,
					CandidateTokens: 1000000,
					TotalTokens:     2000000,
				},
			}

			resp := cost.CalculateTotalCostFromAggregates(aggregates)
			Expect(resp.PromptTokens).To(Equal(int64(2000000)))
			Expect(resp.CandidateTokens).To(Equal(int64(2000000)))
			Expect(resp.TotalTokens).To(Equal(int64(4000000)))
			// Flash 3.8 ($10.50) + Flash 3.5 Lite ($1.75) = $12.25
			Expect(resp.CostUSD).To(Equal(12.25))
			Expect(resp.CostKRW).To(Equal(12.25 * 1380.0))
		})
	})
})

var _ = Describe("Detailed token accounting", func() {
	It("includes tool input and thinking output once, without readding cached input", func() {
		rows := []db.TokenUsage{{Model: "gemini-3.8-flash", PromptTokens: 100, CandidateTokens: 20, TotalTokens: 460,
			UsageMetadata: db.NullableJSONDocument(`{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":40,"toolUsePromptTokenCount":300,"cachedContentTokenCount":50,"totalTokenCount":460}`)}}
		result := cost.CalculateSessionCost("session", rows)
		expected, _ := cost.CalculateTokensCost("gemini-3.8-flash", 400, 60)
		Expect(result.CostUSD).To(Equal(expected))
		Expect(result.TotalTokens).To(Equal(int64(460)))
		Expect(result.ThinkingTokens).To(Equal(int64(40)))
		Expect(result.ToolUseTokens).To(Equal(int64(300)))
		Expect(result.CachedTokens).To(Equal(int64(50)))
		Expect(result.UnmeasuredCalls).To(BeZero())
		total := cost.CalculateTotalCost(rows)
		Expect(total.CostUSD).To(Equal(result.CostUSD))
		aggregate := cost.CalculateTotalCostFromAggregates([]cost.ModelTokenAggregate{{Model: "gemini-3.8-flash", PromptTokens: 100, CandidateTokens: 20, TotalTokens: 460, ThinkingTokens: 40, ToolUseTokens: 300, CachedTokens: 50}})
		Expect(aggregate).To(Equal(total))
	})
	It("distinguishes missing usage from a measured zero in API totals", func() {
		rows := []db.TokenUsage{{Model: "gemini-3.8-flash", UsageMetadata: db.NullableJSONDocument(`{}`)}, {Model: "gemini-3.8-flash", UsageMetadata: db.NullableJSONDocument(`{"promptTokenCount":0,"candidatesTokenCount":0,"totalTokenCount":0}`)}}
		Expect(cost.CalculateSessionCost("session", rows).UnmeasuredCalls).To(Equal(int64(1)))
	})
})

var _ = Describe("Non-token-priced generation", func() {
	It("preserves music tokens but does not invent a Flash-priced bill", func() {
		result := cost.CalculateSessionCost("s", []db.TokenUsage{{Model: "lyria-3-clip-preview", TotalTokens: 100, PromptTokens: 10, CandidateTokens: 90}})
		Expect(result.TotalTokens).To(Equal(int64(100)))
		Expect(result.CostUSD).To(BeZero())
		Expect(result.UnpricedCalls).To(Equal(int64(1)))
	})
})

var _ = Describe("ApplyStageMetrics", func() {
	It("aggregates total and per-stage durations in stage order", func() {
		resp := cost.CalculateSessionCost("s", nil)
		cost.ApplyStageMetrics(&resp, []db.PipelineStageMetric{
			{Stage: "video_analysis", DurationMs: 120000, APICalls: 6},
			{Stage: "injury_analysis", DurationMs: 15000, APICalls: 1},
			{Stage: "video_analysis", DurationMs: 30000, APICalls: 2},
		})
		Expect(resp.TotalDurationMs).To(Equal(int64(165000)))
		Expect(resp.ByStage).To(Equal([]cost.StageDurationItem{
			{Stage: "video_analysis", DurationMs: 150000, APICalls: 8},
			{Stage: "injury_analysis", DurationMs: 15000, APICalls: 1},
		}))
	})
})

var _ = Describe("Batch API 50% discount", func() {
	It("identifies :batch task types and applies a 50% discount to session and total costs", func() {
		Expect(cost.IsBatchTaskType("video:analysis:batch")).To(BeTrue())
		Expect(cost.IsBatchTaskType("session:reanalysis:batch")).To(BeTrue())
		Expect(cost.IsBatchTaskType("video:analysis")).To(BeFalse())

		standardRow := db.TokenUsage{
			TaskType:        "video:analysis",
			Model:           "gemini-4-argon",
			PromptTokens:    1000000,
			CandidateTokens: 1000000,
			TotalTokens:     2000000,
		}
		batchRow := db.TokenUsage{
			TaskType:        "video:analysis:batch",
			Model:           "gemini-4-argon",
			PromptTokens:    1000000,
			CandidateTokens: 1000000,
			TotalTokens:     2000000,
		}

		standardCost := cost.CalculateSessionCost("s1", []db.TokenUsage{standardRow})
		batchCost := cost.CalculateSessionCost("s2", []db.TokenUsage{batchRow})
		Expect(batchCost.CostUSD).To(BeNumerically("~", standardCost.CostUSD*0.5, 1e-6))
		Expect(batchCost.CostKRW).To(BeNumerically("~", standardCost.CostKRW*0.5, 1e-3))

		totalBatch := cost.CalculateTotalCost([]db.TokenUsage{batchRow})
		Expect(totalBatch.CostUSD).To(BeNumerically("~", standardCost.CostUSD*0.5, 1e-6))
	})
})

var _ = Describe("OpenAI pricing", func() {
	DescribeTable("returns exact rates for GPT-6 Luna, Sol, and GPT-6.2/6.3 Astra",
		func(model string, wantInput, wantOutput float64) {
			rate := cost.GetModelRate(model)
			Expect(rate.PromptPerMillion).To(Equal(wantInput))
			Expect(rate.CandidatePerMillion).To(Equal(wantOutput))
			dated := cost.GetModelRateAt(model, time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC))
			Expect(dated).To(Equal(rate))
		},
		Entry("gpt-6-luna", "gpt-6-luna", 0.10, 0.50),
		Entry("gpt-6.2-luna alias", " GPT-6.2-LUNA ", 0.10, 0.50),
		Entry("gpt-6.2-sol", "gpt-6.2-sol", 2.00, 10.00),
		Entry("gpt-6.2-astra", "gpt-6.2-astra", 8.00, 40.00),
		Entry("gpt-6.3-astra", "gpt-6.3-astra", 8.00, 40.00),
		Entry("dated/variant 6.2 astra fallback", "gpt-6.2-astra-2026-10-01", 8.00, 40.00),
		Entry("dated/variant 6.3 astra fallback", "gpt-6.3-astra-2026-12-01", 8.00, 40.00),
	)

	It("prices Astra split visible and reasoning tokens once without double-counting", func() {
		// input=1M @ $8 = $8.00; visible=200k + reasoning=300k = 500k @ $40 = $20.00; total = $28.00.
		// Luna: input=1M @ $0.10 + output=500k @ $0.50 = $0.35. Total session = $28.35.
		rows := []db.TokenUsage{
			{
				Model:           "gpt-6.3-astra",
				TaskType:        "video:wod-synthesis",
				PromptTokens:    1000000,
				CandidateTokens: 200000,
				TotalTokens:     1500000,
				UsageMetadata:   db.NullableJSONDocument(`{"promptTokenCount":1000000,"candidatesTokenCount":200000,"thoughtsTokenCount":300000,"totalTokenCount":1500000}`),
			},
			{
				Model:           "gpt-6-luna",
				TaskType:        "session:normalize-workout",
				PromptTokens:    1000000,
				CandidateTokens: 500000,
				TotalTokens:     1500000,
			},
		}

		session := cost.CalculateSessionCost("openai-session", rows)
		Expect(session.CostUSD).To(Equal(28.35))
		Expect(session.ThinkingTokens).To(Equal(int64(300000)))
		Expect(session.ByModel).To(HaveLen(2))
		Expect(session.ByModel[0].Key).To(Equal("gpt-6.3-astra"))
		Expect(session.ByModel[0].CostUSD).To(Equal(28.00))
		Expect(session.ByModel[1].Key).To(Equal("gpt-6-luna"))
		Expect(session.ByModel[1].CostUSD).To(Equal(0.35))

		total := cost.CalculateTotalCost(rows)
		Expect(total.CostUSD).To(Equal(28.35))

		aggregate := cost.CalculateTotalCostFromAggregates([]cost.ModelTokenAggregate{
			{
				Model:           "gpt-6.3-astra",
				PromptTokens:    1000000,
				CandidateTokens: 200000,
				ThinkingTokens:  300000,
				TotalTokens:     1500000,
			},
			{
				Model:           "gpt-6-luna",
				PromptTokens:    1000000,
				CandidateTokens: 500000,
				TotalTokens:     1500000,
			},
		})
		Expect(aggregate).To(Equal(total))
	})
})
