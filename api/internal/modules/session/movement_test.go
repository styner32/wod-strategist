package session_test

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/session"
)

var _ = Describe("NormalizeMovementHints", func() {
	It("trims blanks and deduplicates case-insensitively while preserving first casing", func() {
		got := session.NormalizeMovementHints([]string{" ", "Pull-up", "pull-up", "  Box Jump  ", "BOX JUMP", "Thruster"})
		Expect(got).To(Equal([]string{"Pull-up", "Box Jump", "Thruster"}))
		Expect(session.NormalizeMovementHints(nil)).To(BeEmpty())
	})
})

var _ = Describe("MovementHintsDocument", func() {
	It("marshals normalized movement hints into JSON", func() {
		doc, err := session.MovementHintsDocument([]string{" Squat Clean ", "squat clean", "Row"})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(doc)).To(Equal(`["Squat Clean","Row"]`))
	})
})

var _ = Describe("DecodeMovementHints", func() {
	It("round-trips valid documents, returns empty slice for nil/empty, and errors on invalid JSON", func() {
		empty, err := session.DecodeMovementHints(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(empty).NotTo(BeNil())
		Expect(empty).To(BeEmpty())

		decoded, err := session.DecodeMovementHints(db.JSONDocument(`[" Wall Ball ", "wall ball", "Burpee"]`))
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded).To(Equal([]string{"Wall Ball", "Burpee"}))

		_, err = session.DecodeMovementHints(db.JSONDocument(`{not-an-array`))
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("ValidateCanonicalSessionID", func() {
	DescribeTable("validates prefixes, dates, ULIDs, and workout type matching",
		func(sessionID, expectedType, wantPrefix string, wantErr error) {
			got, err := session.ValidateCanonicalSessionID(sessionID, expectedType)
			if wantErr != nil {
				Expect(errors.Is(err, wantErr)).To(BeTrue(), "expected %v, got %v", wantErr, err)
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(wantPrefix))
		},
		Entry("valid WOD ID", "WOD-20261201-01ARZ3NDEKTSV4RRFFQ69G5FAV", "", "WOD", nil),
		Entry("valid WARMUP ID", "WARMUP-20261201-01ARZ3NDEKTSV4RRFFQ69G5FAV", "warmup", "WARMUP", nil),
		Entry("valid ACCESSORY ID", "ACCESSORY-20261201-01ARZ3NDEKTSV4RRFFQ69G5FAV", "accessory", "ACCESSORY", nil),
		Entry("valid COOLDOWN ID", "COOLDOWN-20261201-01ARZ3NDEKTSV4RRFFQ69G5FAV", "cooldown", "COOLDOWN", nil),
		Entry("workout type mismatch", "WARMUP-20261201-01ARZ3NDEKTSV4RRFFQ69G5FAV", "wod", "", session.ErrWorkoutTypeMismatch),
		Entry("invalid date", "WOD-20261340-01ARZ3NDEKTSV4RRFFQ69G5FAV", "", "", session.ErrInvalidSessionID),
		Entry("invalid ULID", "WOD-20261201-0000000000000000000000000I", "", "", session.ErrInvalidSessionID),
		Entry("legacy format rejected", "P1-WOD-2026-12-01-08-00", "", "", session.ErrInvalidSessionID),
	)
})
