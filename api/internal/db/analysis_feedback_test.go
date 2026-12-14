package db

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("JSONDocument", func() {
	It("round-trips JSON documents as JSON", func() {
		document := JSONDocument(`{"movement_name":"Pull-up"}`)
		encoded, err := json.Marshal(document)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).To(Equal(`{"movement_name":"Pull-up"}`))

		value, err := document.Value()
		Expect(err).NotTo(HaveOccurred())
		Expect(value).To(Equal(`{"movement_name":"Pull-up"}`))

		var decoded JSONDocument
		Expect(json.Unmarshal(encoded, &decoded)).To(Succeed())
		Expect(string(decoded)).To(Equal(string(document)))
	})
})
