package worker

import (
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/testhelpers"
	"gorm.io/gorm"
)

var (
	workerTestDBOnce sync.Once
	workerTestDB     *gorm.DB
)

func TestWorker(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Worker Suite")
}

var _ = BeforeSuite(func() {
	testhelpers.InitLogger()
	testhelpers.LoadTestEnv()
})

func ensureWorkerTestDB() *gorm.DB {
	workerTestDBOnce.Do(func() {
		var err error
		workerTestDB, err = testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
	})
	return workerTestDB
}

// EnsureWorkerTestDB returns the suite-shared test DB for package worker_test files.
func EnsureWorkerTestDB() *gorm.DB {
	return ensureWorkerTestDB()
}

var _ = AfterSuite(func() {
	if workerTestDB != nil {
		sqlDB, err := workerTestDB.DB()
		Expect(err).NotTo(HaveOccurred())
		Expect(sqlDB.Close()).To(Succeed())
	}
})
