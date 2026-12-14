package workfence_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestWorkfence(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Workfence Suite")
}
