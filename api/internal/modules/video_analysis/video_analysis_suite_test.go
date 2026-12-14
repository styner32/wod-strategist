package video_analysis

import (
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/testhelpers"
	"gorm.io/gorm"
)

var (
	vaTestDB     *gorm.DB
	vaTestDBOnce sync.Once
)

func ensureVideoAnalysisTestDB() *gorm.DB {
	vaTestDBOnce.Do(func() {
		var err error
		vaTestDB, err = testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
	})
	return vaTestDB
}

var _ = BeforeSuite(func() {
	testhelpers.InitLogger()
})

var _ = AfterSuite(func() {
	if vaTestDB == nil {
		return
	}
	sqlDB, err := vaTestDB.DB()
	if err == nil {
		_ = sqlDB.Close()
	}
})

func TestVideoAnalysis(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Video Analysis Suite")
}
