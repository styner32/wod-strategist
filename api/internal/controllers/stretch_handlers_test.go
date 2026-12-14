package controllers

import (
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("bindStretchInput", func() {
	bind := func(body string) (*validatedStretchInput, *httptest.ResponseRecorder) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/stretches", strings.NewReader(body))
		return bindStretchInput(c), recorder
	}

	It("keeps the first spelling of each alias and excludes the normalized name", func() {
		req, _ := bind(`{
			"name": "  Pigeon Pose  ",
			"aliases": ["pigeon-pose", " Hip Opener ", "hip--opener", " 비둘기 자세 "]
		}`)
		Expect(req).NotTo(BeNil())
		Expect(req.Name).To(Equal("Pigeon Pose"))
		Expect(req.nameKey).To(Equal("pigeon pose"))
		Expect(req.Aliases).To(Equal([]string{"Hip Opener", "비둘기 자세"}))
		Expect(req.aliasKeys).To(Equal([]string{"hip opener", "비둘기 자세"}))
	})

	It("rejects a blank alias before checking database conflicts", func() {
		req, response := bind(`{"name":"Pigeon Pose","aliases":["  "]}`)
		Expect(req).To(BeNil())
		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(response.Body.String()).To(MatchJSON(`{"error":"alias must be between 1 and 120 characters"}`))
	})
})
