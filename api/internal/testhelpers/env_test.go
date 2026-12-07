package testhelpers

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("LoadTestEnv", func() {
	It("loads api/.env.test regardless of package depth", func() {
		Expect(LoadTestEnv()).To(Succeed())
	})
})
