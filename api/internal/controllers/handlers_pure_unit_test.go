package controllers

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("escapeLikePattern", func() {
	DescribeTable("escapes LIKE wildcard and backslash characters",
		func(input, expected string) {
			Expect(escapeLikePattern(input)).To(Equal(expected))
		},
		Entry("normal text without wildcards", "pull-up", "pull-up"),
		Entry("percent sign", "50% snatch", `50\% snatch`),
		Entry("underscore", "dead_lift", `dead\_lift`),
		Entry("backslash", `back\squat`, `back\\squat`),
		Entry("combined special characters", `100%_clean\jerk`, `100\%\_clean\\jerk`),
		Entry("empty string", "", ""),
	)
})

var _ = Describe("buildUploadObjectName", func() {
	DescribeTable("routes only profile-scoped recording chunks to tmp/",
		func(profileID uint, sessionID, filename, want string) {
			Expect(buildUploadObjectName(profileID, sessionID, filename)).To(Equal(want))
		},
		Entry("mp4 chunk with profile", uint(10), "WOD-20261223-01ABC", "chunk_abc_01DEF.mp4", "tmp/10/WOD-20261223-01ABC/chunk_abc_01DEF.mp4"),
		Entry("mov chunk uppercase ext", uint(10), "WOD-20261223-01ABC", "chunk_abc_01DEF.MOV", "tmp/10/WOD-20261223-01ABC/chunk_abc_01DEF.MOV"),
		Entry("chunk without profile stays under videos/0", uint(0), "WOD-20261223-01ABC", "chunk_abc_01DEF.mp4", "videos/0/WOD-20261223-01ABC/chunk_abc_01DEF.mp4"),
		Entry("apple ai json stays permanent", uint(10), "WOD-20261223-01ABC", "apple_ai_01DEF.json", "videos/10/WOD-20261223-01ABC/apple_ai_01DEF.json"),
		Entry("environment jpg stays permanent", uint(10), "WOD-20261223-01ABC", "environment_01DEF.jpg", "videos/10/WOD-20261223-01ABC/environment_01DEF.jpg"),
		Entry("non-chunk video stays permanent", uint(10), "WOD-20261223-01ABC", "video.mp4", "videos/10/WOD-20261223-01ABC/video.mp4"),
		Entry("chunk non-video extension stays permanent", uint(10), "WOD-20261223-01ABC", "chunk_meta.json", "videos/10/WOD-20261223-01ABC/chunk_meta.json"),
	)
})

var _ = Describe("isValidSessionGCSURI", func() {
	DescribeTable("accepts both tmp/ and legacy videos/ session prefixes",
		func(uri string, profileID uint, sessionID string, want bool) {
			Expect(isValidSessionGCSURI(uri, profileID, sessionID)).To(Equal(want))
		},
		Entry("tmp prefix", "gs://test-bucket/tmp/10/WOD-20261223-01ABC/chunk_1.mp4", uint(10), "WOD-20261223-01ABC", true),
		Entry("videos prefix", "gs://test-bucket/videos/10/WOD-20261223-01ABC/chunk_1.mp4", uint(10), "WOD-20261223-01ABC", true),
		Entry("legacy videos/0 prefix", "gs://test-bucket/videos/0/WOD-20261223-01ABC/chunk_1.mp4", uint(10), "WOD-20261223-01ABC", true),
		Entry("legacy flat prefix", "gs://test-bucket/videos/WOD-20261223-01ABC_chunk_1.mp4", uint(10), "WOD-20261223-01ABC", true),
		Entry("mismatched profile in tmp", "gs://test-bucket/tmp/99/WOD-20261223-01ABC/chunk_1.mp4", uint(10), "WOD-20261223-01ABC", false),
		Entry("mismatched session in tmp", "gs://test-bucket/tmp/10/WOD-OTHER/chunk_1.mp4", uint(10), "WOD-20261223-01ABC", false),
		Entry("unknown top-level prefix", "gs://test-bucket/other/10/WOD-20261223-01ABC/chunk_1.mp4", uint(10), "WOD-20261223-01ABC", false),
	)
})

var _ = Describe("validRecordingSourceObject", func() {
	DescribeTable("validates recording chunk paths across tmp/ and legacy videos/",
		func(object string, profileID uint, sessionID string, want bool) {
			Expect(validRecordingSourceObject(object, profileID, sessionID)).To(Equal(want))
		},
		Entry("tmp mp4 chunk", "tmp/10/WOD-20261223-01ABC/chunk_001.mp4", uint(10), "WOD-20261223-01ABC", true),
		Entry("tmp mov chunk", "tmp/10/WOD-20261223-01ABC/chunk_001.mov", uint(10), "WOD-20261223-01ABC", true),
		Entry("legacy videos mp4 chunk", "videos/10/WOD-20261223-01ABC/chunk_001.mp4", uint(10), "WOD-20261223-01ABC", true),
		Entry("rejects nested path in tmp", "tmp/10/WOD-20261223-01ABC/derived/chunks/1/a.mp4", uint(10), "WOD-20261223-01ABC", false),
		Entry("rejects merged output name", "tmp/10/WOD-20261223-01ABC/merged.mp4", uint(10), "WOD-20261223-01ABC", false),
		Entry("rejects non-video ext", "tmp/10/WOD-20261223-01ABC/chunk_001.json", uint(10), "WOD-20261223-01ABC", false),
		Entry("rejects wrong profile", "tmp/11/WOD-20261223-01ABC/chunk_001.mp4", uint(10), "WOD-20261223-01ABC", false),
	)
})
