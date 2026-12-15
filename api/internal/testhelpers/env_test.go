package testhelpers

import (
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("LoadTestEnv", func() {
	It("loads api/.env.test regardless of package depth", func() {
		Expect(LoadTestEnv()).To(Succeed())
	})

	It("loads api/.env.test even when called from an unrelated working directory", func() {
		origDir, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(GinkgoT().TempDir())).To(Succeed())
		DeferCleanup(func() {
			Expect(os.Chdir(origDir)).To(Succeed())
		})

		Expect(LoadTestEnv()).To(Succeed())
	})
})
