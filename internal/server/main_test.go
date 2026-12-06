package server_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

const postgresImage = "postgres:18"

// pg is the PostgreSQL container shared by the whole test package. Each test
// gets its own database inside it.
var pg struct {
	adminURL string
	err      error
}

func TestMain(m *testing.M) {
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
	os.Exit(code)
}

// newDatabase creates an empty database for one test and returns its URL.
// Tests are skipped when Docker is unavailable.
func newDatabase(t *testing.T) string {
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

	name := fmt.Sprintf("t_%d_%s", time.Now().UnixNano(), randomString())
	// Database names cannot be bound as parameters; this one is generated here.
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE "%s"`, sanitize(name))); err != nil {
		t.Fatalf("creating test database: %v", err)
	}
	u, err := url.Parse(pg.adminURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + sanitize(name)
	t.Cleanup(func() { dropDatabase(sanitize(name)) })
	return u.String()
}

func dropDatabase(name string) {
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, pg.adminURL)
	if err != nil {
		return
	}
	defer admin.Close(ctx)
	_, _ = admin.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, name))
}

// sanitize keeps generated names to characters that are safe in an identifier.
func sanitize(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	return string(out)
}
