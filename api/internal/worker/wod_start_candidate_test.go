package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
)

var _ = Describe("WOD start candidate selection", func() {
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

	It("probes only the earliest valid candidate even if supplied out of order", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())
		mockGeminiTextSuccess(transport, `{"seconds":43,"target_confirmed":true,"preceding_activity":"rest_setup","evidence":"first visible burpee"}`)
		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		segments := []Segment{
			{Start: "04:00", End: "04:45", Type: "Row"},
			{Start: "bad", End: "00:19", Type: "Run"},
			{Start: "00:40", End: "01:10", Type: "Burpee"},
		}
		got := w.detectWODStart(context.Background(), VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 5 * time.Minute},
			segments, nil)

		Expect(got.Status).To(Equal("confirmed"))
		Expect(got.Seconds).To(HaveValue(Equal(43.0)))
		Expect(got.EndSeconds).To(HaveValue(Equal(285.0)))
		Expect(segments[0].Type).To(Equal("Row"), "candidate selection must not reorder the caller's slice")
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(1))
		var body struct {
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
		Expect(body.Contents[0].Parts[0].VideoMetadata.StartOffset).To(Equal("10s"))
		Expect(body.Contents[0].Parts[0].VideoMetadata.EndOffset).To(Equal("70s"))
	})
})
