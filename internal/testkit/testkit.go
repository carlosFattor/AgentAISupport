// Package testkit holds helpers shared by test suites: a PostgreSQL container
// started once per test binary, one database per test, and a controllable clock.
package testkit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

const postgresImage = "postgres:18"

var pg struct {
	adminURL string
	err      error
}

// Run starts the shared PostgreSQL container, runs the tests and removes the
// container. Use it from TestMain: os.Exit(testkit.Run(m)). Tests that need a
// database are skipped, with a message, when Docker is unavailable.
func Run(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	container, err := postgres.Run(ctx, postgresImage,
		postgres.WithDatabase("postgres"),
		postgres.WithUsername("test"),
		postgres.WithPassword("test"),
		postgres.BasicWaitStrategies(),
	)
	if err == nil {
		pg.adminURL, pg.err = container.ConnectionString(ctx, "sslmode=disable")
	} else {
		pg.err = err
	}
	cancel()

	code := m.Run()

	if container != nil {
		_ = testcontainers.TerminateContainer(container)
	}
	return code
}

// NewDatabase creates an empty database for one test and returns its URL.
func NewDatabase(t *testing.T) string {
	t.Helper()
	if pg.err != nil {
		t.Skipf("PostgreSQL test container unavailable (is Docker running?): %v", pg.err)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, pg.adminURL)
	if err != nil {
		t.Fatalf("connecting to the admin database: %v", err)
	}
	defer admin.Close(ctx)

	name := fmt.Sprintf("t_%d_%s", time.Now().UnixNano(), randomHex())
	// Database names cannot be bound as parameters; this one is generated here
	// from digits, hex and underscores only.
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE "%s"`, name)); err != nil {
		t.Fatalf("creating test database: %v", err)
	}
	u, err := url.Parse(pg.adminURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	t.Cleanup(func() { DropDatabase(name) })
	return u.String()
}

// DropDatabase removes a database, disconnecting anyone still using it.
func DropDatabase(name string) {
	ctx := context.Background()
	if !safeIdentifier(name) {
		return
	}
	admin, err := pgx.Connect(ctx, pg.adminURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testkit: could not drop database %s: %v\n", name, err)
		return
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, name)); err != nil {
		fmt.Fprintf(os.Stderr, "testkit: could not drop database %s: %v\n", name, err)
	}
}

func safeIdentifier(s string) bool {
	return s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == ""
}

func randomHex() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the system random source failing is not recoverable
	}
	return hex.EncodeToString(b)
}

// Clock is a controllable clock safe for concurrent use.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

func NewClock() *Clock { return &Clock{t: time.Now().Truncate(time.Second)} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}
