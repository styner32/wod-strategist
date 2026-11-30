package video_analysis

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestVideoAnalysis(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Video Analysis Suite")
}
