package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/wodeval"
	"go.uber.org/zap"
	"google.golang.org/genai"
)

const immediateWODStartReply = `{
    "decision": "onset_confirmed",
    "seconds": 0,
    "target_confirmed": true,
    "preceding_activity": "unknown",
    "evidence": "target starts the first exercise on the first frame"
}`

var _ = Describe("filterSegments", func() {
	It("orders fallback index windows by media time and discards malformed or empty intervals", func() {
		segments := parseSegments(`[
			{"start":"10:00","end":"10:30","type":"Row"},
			{"start":"invalid","end":"0:18","type":"Run"},
			{"start":"0:08","end":"0:08","type":"Run"},
			{"start":"0:12","end":"0:10","type":"Run"},
			{"start":"2:00.25","end":"2:45","type":"Burpee"}
		]`)
		Expect(filterSegments(segments, 15*time.Minute)).To(Equal([]Segment{
			{Start: "2:00.25", End: "2:45", Type: "Burpee"},
			{Start: "10:00", End: "10:30", Type: "Row"},
		}))
	})
})

var _ = Describe("buildWODStartProbes", func() {
	DescribeTable("bounds the first window around the candidate",
		func(seg Segment, duration, from, to time.Duration) {
			probes := buildWODStartProbes([]Segment{seg}, duration, 1)
			Expect(probes).To(HaveLen(1))
			Expect(probes[0].winStart).To(Equal(from))
			Expect(probes[0].winEnd).To(Equal(to))
		},
		Entry("short set near the start", Segment{Start: "0:03", End: "0:08"},
			time.Minute, time.Duration(0), 18*time.Second),
		Entry("set ending between 15 and 30 seconds after onset", Segment{Start: "0:40", End: "1:02"},
			2*time.Minute, 10*time.Second, 62*time.Second),
		Entry("video ends before the minimum lookahead", Segment{Start: "0:55", End: "1:02"},
			time.Minute, 25*time.Second, time.Minute),
	)

	It("spends the fourth request on a new candidate after covering a nested segment", func() {
		probes := buildWODStartProbes([]Segment{
			{Start: "01:00", End: "02:30"},
			{Start: "01:00", End: "01:30"},
			{Start: "04:00", End: "04:30"},
		}, 5*time.Minute, 4)

		Expect(probes).To(HaveLen(4))
		Expect(probes[3].winStart).To(Equal(210 * time.Second))
		Expect(probes[3].winEnd).To(Equal(270 * time.Second))
	})

	It("inspects only the uncovered tail with overlap when a later candidate extends a long one", func() {
		probes := buildWODStartProbes([]Segment{
			{Start: "01:00", End: "02:30"},
			{Start: "01:10", End: "02:45"},
		}, 5*time.Minute, 4)

		Expect(probes).To(HaveLen(4))
		Expect(probes[3].winStart).To(Equal(140 * time.Second))
		Expect(probes[3].winEnd).To(Equal(165 * time.Second))
		Expect(probes[3].candidateSecs).To(Equal(150.0))
	})
})

var _ = Describe("applyWODStartResponse", func() {
	It("allows an onset at the first frame without preceding footage", func() {
		got, advance := applyWODStartResponse(
			immediateWODStartReply, []Segment{{Start: "00:00", End: "00:30"}},
			0, 30*time.Second, 30, wodeval.Start{Status: "unresolved"},
		)
		Expect(advance).To(BeFalse())
		Expect(got.Seconds).To(HaveValue(Equal(0.0)))
		Expect(got.Status).To(Equal("confirmed"))
	})

	DescribeTable("preserves the first set without probing later candidates",
		func(reply string) {
			segments := []Segment{{Start: "01:00", End: "01:30"}}
			got, advance := applyWODStartResponse(
				reply, segments, 30*time.Second, 90*time.Second, 90,
				wodeval.Start{Status: "unresolved"},
			)
			Expect(advance).To(BeFalse())
			Expect(got.Status).To(Equal("unresolved"))
			Expect(got.Seconds).To(BeNil())
		},
		Entry("missing seconds", `{
			"decision":"no_target_exercise","target_confirmed":false,
			"preceding_activity":"rest_setup","evidence":"setup only"
		}`),
		Entry("missing preceding activity", `{
			"decision":"no_target_exercise","seconds":null,"target_confirmed":false,"evidence":"setup only"
		}`),
		Entry("missing target confirmation", `{
			"decision":"no_target_exercise","seconds":null,"preceding_activity":"rest_setup","evidence":"setup only"
		}`),
		Entry("unknown preceding activity", `{
			"decision":"no_target_exercise","seconds":null,"target_confirmed":false,
			"preceding_activity":"unknown","evidence":"athlete occluded"
		}`),
		Entry("no explicit decision", `{
			"seconds":null,"target_confirmed":false,"preceding_activity":"rest_setup","evidence":"identity uncertain"
		}`),
		Entry("ambiguous with a proposed time", `{
			"decision":"ambiguous","seconds":63,"target_confirmed":true,
			"preceding_activity":"rest_setup","evidence":"possible first pull"
		}`),
		Entry("null onset despite a confirmed decision", `{
			"decision":"onset_confirmed","seconds":null,"target_confirmed":true,
			"preceding_activity":"rest_setup","evidence":"no clear start"
		}`),
	)
})

var _ = Describe("detectWODStart", Ordered, ContinueOnFailure, func() {
	var transport *testhelpers.MockTransport
	var w *Worker
	upload := &gemini.UploadResult{
		FileURI:       "https://example.com/video",
		MIMEType:      "video/mp4",
		VideoDuration: 5 * time.Minute,
	}
	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())
		w = &Worker{GeminiClient: client, logger: zap.NewNop()}
	})
	BeforeEach(func() { transport.Reset() })

	It("stops on an occluded athlete and leaves both sets intact", func() {
		mockGeminiTextSuccess(transport, `{
			"decision":"ambiguous","seconds":null,"target_confirmed":false,
			"preceding_activity":"unknown","evidence":"athlete occluded, cannot identify"
		}`)
		segments := []Segment{
			{Start: "01:00", End: "01:30", Type: "Clean"},
			{Start: "04:00", End: "04:30", Type: "Clean"},
		}
		got := w.detectWODStart(context.Background(), VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, upload, segments, nil)
		Expect(got.Status).To(Equal("unresolved"))
		Expect(trimWODSegments(segments, got)).To(Equal(segments))
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(transport.Verify()).To(Succeed())
	})

	It("advances after a verified background-only window and finds the onset in the tail", func() {
		mockGeminiTextSuccess(transport, `{
			"decision":"no_target_exercise","seconds":null,"target_confirmed":false,
			"preceding_activity":"rest_setup","evidence":"only a background athlete is lifting"
		}`)
		mockGeminiTextSuccess(transport, `{
			"decision":"onset_confirmed","seconds":95,"target_confirmed":true,
			"preceding_activity":"rest_setup","evidence":"target starts the first clean"
		}`)
		segments := []Segment{
			{Start: "01:00", End: "02:30", Type: "Clean"},
			{Start: "04:00", End: "04:30", Type: "Clean"},
		}
		got := w.detectWODStart(context.Background(), VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, upload, segments, nil)
		Expect(got.Seconds).To(HaveValue(Equal(95.0)))
		Expect(trimWODSegments(segments, got)).To(HaveLen(2))
		Expect(transport.Requests()).To(HaveLen(2))
		Expect(transport.Verify()).To(Succeed())
	})

	It("probes only the earliest valid candidate even if supplied out of order", func() {
		mockGeminiTextSuccess(transport, `{
			"decision":"onset_confirmed","seconds":43,"target_confirmed":true,
			"preceding_activity":"rest_setup","evidence":"first visible burpee"
		}`)
		segments := []Segment{
			{Start: "04:00", End: "04:45", Type: "Row"},
			{Start: "bad", End: "00:19", Type: "Run"},
			{Start: "00:40", End: "01:10", Type: "Burpee"},
		}
		got := w.detectWODStart(context.Background(), VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, upload, segments, nil)

		Expect(got.Status).To(Equal("confirmed"))
		Expect(got.Seconds).To(HaveValue(Equal(43.0)))
		Expect(got.EndSeconds).To(HaveValue(Equal(285.0)))
		Expect(segments[0].Type).To(Equal("Row"), "candidate selection must not reorder the caller's slice")
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(1))
		var body struct {
			GenerationConfig struct {
				ResponseMimeType string
				ResponseSchema   genai.Schema
				MaxOutputTokens  int32
			}
			Contents []struct {
				Parts []struct {
					VideoMetadata struct {
						StartOffset string
						EndOffset   string
					}
				}
			}
		}
		Expect(json.Unmarshal(transport.Requests()[0].Body, &body)).To(Succeed())
		Expect(body.GenerationConfig.ResponseMimeType).To(Equal("application/json"))
		Expect(body.GenerationConfig.MaxOutputTokens).To(Equal(video_analysis.ChunkMaxOutputTokens))
		schema := body.GenerationConfig.ResponseSchema
		Expect(schema.Required).To(ConsistOf("decision", "seconds", "target_confirmed", "preceding_activity", "evidence"))
		Expect(schema.PropertyOrdering).To(Equal(schema.Required))
		Expect(schema.Properties["decision"].Enum).To(ConsistOf("onset_confirmed", "no_target_exercise", "ambiguous"))
		Expect(schema.Properties["seconds"].Nullable).To(HaveValue(BeTrue()))
		Expect(schema.Properties["seconds"].Minimum).To(HaveValue(Equal(0.0)))
		Expect(schema.Properties["seconds"].Maximum).To(HaveValue(Equal(upload.VideoDuration.Seconds())))
		Expect(body.Contents[0].Parts[0].VideoMetadata.StartOffset).To(Equal("10s"))
		Expect(body.Contents[0].Parts[0].VideoMetadata.EndOffset).To(Equal("70s"))
	})
})
