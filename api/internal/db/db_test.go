package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("normalizeDatabaseURL", func() {
	It("supports a PostgreSQL URL", func() {
		dsn, err := normalizeDatabaseURL("postgresql://sunjinlee@localhost:5432/wod_dev")
		Expect(err).NotTo(HaveOccurred())

		config, err := pgx.ParseConfig(dsn)
		Expect(err).NotTo(HaveOccurred())
		Expect(config.User).To(Equal("sunjinlee"))
		Expect(config.Host).To(Equal("localhost"))
		Expect(config.Port).To(Equal(uint16(5432)))
		Expect(config.Database).To(Equal("wod_dev"))
	})

	It("trims surrounding whitespace and quotes", func() {
		dsn, err := normalizeDatabaseURL("  \"postgresql://sunjinlee@localhost:5432/wod_dev?sslmode=disable\"  \n")
		Expect(err).NotTo(HaveOccurred())
		Expect(dsn).To(Equal("postgresql://sunjinlee@localhost:5432/wod_dev?sslmode=disable"))
	})

	It("rejects an empty quoted value", func() {
		_, err := normalizeDatabaseURL("  \"\"  ")
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("PoolConfig", func() {
	It("keeps max 2 server instances and 1 worker within the 18-connection budget", func() {
		Expect(DefaultMaxOpenConns).To(Equal(18))
		Expect(DefaultServerMaxOpenConns).To(Equal(6))
		Expect(DefaultWorkerMaxOpenConns).To(Equal(6))
		Expect(DefaultMaxIdleConns).To(Equal(2))
		Expect(DefaultConnMaxIdleTime).To(Equal(30 * time.Second))
		Expect(2*DefaultServerMaxOpenConns + DefaultWorkerMaxOpenConns).To(Equal(DefaultMaxOpenConns))
	})

	It("uses bounded idle defaults to release burst connections and clamps oversized idle limits", func() {
		defaults := normalizePoolConfig(PoolConfig{})
		Expect(defaults.MaxOpenConns).To(Equal(DefaultMaxOpenConns))
		Expect(defaults.MaxIdleConns).To(Equal(DefaultMaxIdleConns))
		Expect(defaults.ConnMaxIdleTime).To(Equal(DefaultConnMaxIdleTime))
		Expect(defaults.ConnMaxLifetime).To(Equal(DefaultConnMaxLifetime))

		tinyPool := normalizePoolConfig(PoolConfig{MaxOpenConns: 1})
		Expect(tinyPool.MaxOpenConns).To(Equal(1))
		Expect(tinyPool.MaxIdleConns).To(Equal(1))

		workerPool := normalizePoolConfig(PoolConfig{MaxOpenConns: DefaultWorkerMaxOpenConns, MaxIdleConns: 99})
		Expect(workerPool.MaxOpenConns).To(Equal(6))
		Expect(workerPool.MaxIdleConns).To(Equal(6))

		custom := normalizePoolConfig(PoolConfig{
			MaxOpenConns:    10,
			MaxIdleConns:    4,
			ConnMaxIdleTime: 2 * time.Minute,
			ConnMaxLifetime: 15 * time.Minute,
		})
		Expect(custom.MaxOpenConns).To(Equal(10))
		Expect(custom.MaxIdleConns).To(Equal(4))
		Expect(custom.ConnMaxIdleTime).To(Equal(2 * time.Minute))
		Expect(custom.ConnMaxLifetime).To(Equal(15 * time.Minute))
	})

	It("applies MaxOpenConnections to sql.DB without opening network connections", func() {
		sqlDB, err := sql.Open("pgx", "postgresql://sunjinlee@localhost:5432/wod_dev?sslmode=disable")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(sqlDB.Close)

		resolved := applyPoolConfig(sqlDB, PoolConfig{MaxOpenConns: DefaultWorkerMaxOpenConns})
		Expect(resolved.MaxOpenConns).To(Equal(DefaultWorkerMaxOpenConns))
		Expect(resolved.MaxIdleConns).To(Equal(DefaultMaxIdleConns))
		Expect(sqlDB.Stats().MaxOpenConnections).To(Equal(DefaultWorkerMaxOpenConns))
	})
})

var _ = Describe("ConnectWithPoolContext", func() {
	It("skips the automatic GORM ping when startup is already canceled", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		db, err := ConnectWithPoolContext(ctx, "postgres://localhost:1/test?connect_timeout=60", PoolConfig{
			ConnectRetryBudget: DefaultStartupConnectBudget,
		})
		Expect(db).To(BeNil())
		Expect(err).To(MatchError(context.Canceled))
	})
})

var _ = Describe("isTransientConnectError", func() {
	DescribeTable("classifies PostgreSQL startup and connection errors",
		func(err error, want bool) {
			Expect(isTransientConnectError(err)).To(Equal(want))
		},
		Entry("nil", nil, false),
		Entry("net.OpError", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, true),
		Entry("ECONNREFUSED", syscall.ECONNREFUSED, true),
		Entry("ENETUNREACH", syscall.ENETUNREACH, true),
		Entry("context deadline exceeded", context.DeadlineExceeded, true),
		Entry("pgconn.ConnectError", &pgconn.ConnectError{}, true),
		Entry("PgError cannot_connect_now (57P03)", &pgconn.PgError{Code: "57P03"}, true),
		Entry("PgError connection_failure (08006)", &pgconn.PgError{Code: "08006"}, true),
		Entry("PgError too_many_connections (53300)", &pgconn.PgError{Code: "53300"}, true),
		Entry("PgError invalid_password (28P01)", &pgconn.PgError{Code: "28P01"}, false),
		Entry("PgError invalid_catalog_name (3D000)", &pgconn.PgError{Code: "3D000"}, false),
		Entry("context canceled", context.Canceled, false),
		Entry("generic error", errors.New("bad config"), false),
	)
})

var _ = Describe("pingWithRetry", func() {
	startup := PoolConfig{ConnectRetryBudget: DefaultStartupConnectBudget}

	It("limits the first ping to five seconds under the startup budget", func() {
		var remaining time.Duration
		err := pingWithRetry(context.Background(), startup, func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			Expect(ok).To(BeTrue())
			remaining = time.Until(deadline)
			return nil
		}, sleepWithContext)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(BeNumerically("~", 5*time.Second, time.Second))
	})

	It("retries a dropped ping and caps exponential backoff at four seconds", func() {
		var delays []time.Duration
		err := pingWithRetry(context.Background(), startup, func(ctx context.Context) error {
			if len(delays) < 4 {
				return driver.ErrBadConn
			}
			return nil
		}, func(_ context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(delays).To(Equal([]time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second}))
	})

	It("uses a fresh context after an attempt times out", func(ctx SpecContext) {
		attempts := 0
		pool := PoolConfig{ConnectRetryBudget: time.Second, ConnectAttemptTimeout: 10 * time.Millisecond}
		err := pingWithRetry(ctx, pool, func(attempt context.Context) error {
			attempts++
			if attempts == 1 {
				<-attempt.Done()
			}
			return attempt.Err()
		}, func(context.Context, time.Duration) error { return nil })
		Expect(err).NotTo(HaveOccurred())
		Expect(attempts).To(Equal(2))
	}, SpecTimeout(2*time.Second))

	It("rejects a late success after the total budget expires during a ping", func(ctx SpecContext) {
		pool := PoolConfig{ConnectRetryBudget: 10 * time.Millisecond}
		err := pingWithRetry(ctx, pool, func(attempt context.Context) error {
			<-attempt.Done()
			return nil
		}, sleepWithContext)
		Expect(err).To(MatchError(context.DeadlineExceeded))
	}, SpecTimeout(2*time.Second))

	It("rejects a successful ping if shutdown was requested during the attempt", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		err := pingWithRetry(ctx, startup, func(context.Context) error {
			cancel()
			return nil
		}, sleepWithContext)
		Expect(err).To(MatchError(context.Canceled))
	})

	It("interrupts backoff on cancellation", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		err := pingWithRetry(ctx, startup, func(context.Context) error {
			return syscall.ECONNREFUSED
		}, func(ctx context.Context, delay time.Duration) error {
			cancel()
			return sleepWithContext(ctx, delay)
		})
		Expect(err).To(MatchError(context.Canceled))
	})

	It("stops during backoff when the total budget expires", func() {
		attempts := 0
		pool := PoolConfig{ConnectRetryBudget: 10 * time.Millisecond}
		err := pingWithRetry(context.Background(), pool, func(context.Context) error {
			attempts++
			return syscall.ECONNREFUSED
		}, sleepWithContext)
		Expect(err).To(MatchError(context.DeadlineExceeded))
		Expect(attempts).To(Equal(1))
	})

	DescribeTable("returns the first error without retrying",
		func(pool PoolConfig, cause error) {
			attempts := 0
			err := pingWithRetry(context.Background(), pool, func(context.Context) error {
				attempts++
				return cause
			}, sleepWithContext)
			Expect(err).To(MatchError(cause))
			Expect(attempts).To(Equal(1))
		},
		Entry("no retry budget", PoolConfig{}, syscall.ECONNREFUSED),
		Entry("permanent authentication failure", startup, &pgconn.PgError{Code: "28P01"}),
	)
})
