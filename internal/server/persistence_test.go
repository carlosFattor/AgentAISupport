package server_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/carlosFattor/AgentAISupport/internal/server"
)

func TestSessionsSurviveARestart(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	tk := bot.login(alice)
	before := e.whoami(tk.Access)

	e.restart()

	if after := e.whoami(tk.Access); after != before {
		t.Fatalf("whoami after restart = %+v, want %+v", after, before)
	}
	status, body := bot.refresh(tk.Refresh)
	if status != http.StatusOK {
		t.Fatalf("refresh after restart failed: %d %v", status, body)
	}
	if got := e.whoami(toTokens(t, body).Access); got.UserID != before.UserID {
		t.Fatalf("renewed token resolves to %+v, want the same user as before the restart", got)
	}
	if again := e.whoami(bot.login(alice).Access); again.UserID != before.UserID {
		t.Fatalf("signing in again after a restart created a new user: %+v", again)
	}
}

func TestTwoInstancesShareOneDatabase(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	e.addInstance() // requests now alternate between two instances
	bot := e.newOpenBot()

	// Each step of the sign-in can land on a different instance.
	tk := bot.login(alice)
	for range 4 {
		if got := e.whoami(tk.Access); got.DisplayName != "Alice" {
			t.Fatalf("whoami = %+v, want Alice on every instance", got)
		}
	}
	status, body := bot.refresh(tk.Refresh)
	if status != http.StatusOK {
		t.Fatalf("refresh across instances failed: %d %v", status, body)
	}

	adminTk := bot.login(root)
	res := e.mustCallTool(adminTk.Access, "list_users", nil)
	if got := len(usersFrom(t, res)); got != 2 {
		t.Fatalf("list_users sees %d users, want 2", got)
	}
}

func TestConcurrentFirstLoginsCreateExactlyOneUser(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()

	const attempts = 12
	var wg, atGate sync.WaitGroup
	gate := make(chan struct{})
	atGate.Add(attempts)
	results := make([]tokens, attempts)
	errs := make([]error, attempts)
	for i := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = bot.tryLogin(alice, func() {
				atGate.Done()
				<-gate
			})
		}()
	}
	go func() {
		reached := make(chan struct{})
		go func() { atGate.Wait(); close(reached) }()
		select {
		case <-reached:
		case <-time.After(15 * time.Second): // a sign-in failed before the gate; do not hang
		}
		close(gate)
	}()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("login %d failed: %v", i, err)
		}
	}
	ids := map[string]bool{}
	for _, tk := range results {
		ids[e.whoami(tk.Access).UserID] = true
	}
	if len(ids) != 1 {
		t.Fatalf("concurrent first logins produced %d users, want 1", len(ids))
	}
	adminTk := bot.login(root)
	users := usersFrom(t, e.mustCallTool(adminTk.Access, "list_users", nil))
	if len(users) != 2 { // alice and root
		t.Fatalf("list_users = %d users, want 2", len(users))
	}
}

func TestConcurrentRedemptionSucceedsOnce(t *testing.T) {
	const attempts = 8
	race := func(t *testing.T, redeem func(i int) int) {
		t.Helper()
		var wg sync.WaitGroup
		statuses := make([]int, attempts)
		for i := range attempts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				statuses[i] = redeem(i)
			}()
		}
		wg.Wait()
		ok := 0
		for _, s := range statuses {
			if s == http.StatusOK {
				ok++
			}
		}
		if ok != 1 {
			t.Fatalf("statuses = %v, want exactly one 200", statuses)
		}
	}

	t.Run("refresh token", func(t *testing.T) {
		e := newEnv(t)
		bot := e.newOpenBot()
		tk := bot.login(alice)
		race(t, func(int) int {
			status, _ := bot.refresh(tk.Refresh)
			return status
		})
	})

	t.Run("authorization code", func(t *testing.T) {
		e := newEnv(t)
		bot := e.newOpenBot()
		p := newPKCE()
		code := bot.browserLogin(alice, p).Query().Get("code")
		race(t, func(int) int {
			status, _ := bot.exchangeCode(code, p.verifier)
			return status
		})
	})
}

func TestMigrationsApplyOnACleanDatabaseEvenWhenInstancesStartTogether(t *testing.T) {
	cfg := newEnv(t).cfg
	cfg.DatabaseURL = newDatabase(t)

	const instances = 4
	var wg sync.WaitGroup
	errs := make([]error, instances)
	servers := make([]*server.Server, instances)
	for i := range instances {
		wg.Add(1)
		go func() {
			defer wg.Done()
			servers[i], errs[i] = server.New(context.Background(), cfg)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("instance %d failed to start: %v", i, err)
		}
		defer servers[i].Close()
	}

	// Starting again on an up-to-date database is harmless.
	again, err := server.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("restart on an up-to-date database failed: %v", err)
	}
	again.Close()
}

func TestHealthAndReadiness(t *testing.T) {
	e := newEnv(t)
	status := func(path string) int {
		resp, err := http.Get(e.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := status("/healthz"); got != http.StatusOK {
		t.Errorf("/healthz = %d, want 200", got)
	}
	if got := status("/readyz"); got != http.StatusOK {
		t.Errorf("/readyz = %d, want 200", got)
	}

	// The database disappearing makes the instance unready but still alive.
	u, _ := url.Parse(e.cfg.DatabaseURL)
	dropDatabase(strings.TrimPrefix(u.Path, "/"))

	if got := status("/healthz"); got != http.StatusOK {
		t.Errorf("/healthz without a database = %d, want 200", got)
	}
	if got := status("/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz without a database = %d, want 503", got)
	}
}

func TestStartupRefusesWeakOrMissingConfiguration(t *testing.T) {
	// A real database, so a refusal can only come from the configuration itself.
	good := newEnv(t).cfg
	good.DatabaseURL = newDatabase(t)

	t.Run("a valid configuration starts", func(t *testing.T) {
		srv, err := server.New(context.Background(), good)
		if err != nil {
			t.Fatalf("expected a valid configuration to start: %v", err)
		}
		srv.Close()
	})

	cases := map[string]func(*server.Config){
		"missing signing key": func(c *server.Config) { c.SigningKey = nil },
		"short signing key":   func(c *server.Config) { c.SigningKey = []byte("too-short") },
		"missing database":    func(c *server.Config) { c.DatabaseURL = "" },
		"negative lifetime":   func(c *server.Config) { c.AccessTokenTTL = -time.Second },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := good
			mutate(&cfg)
			if srv, err := server.New(context.Background(), cfg); err == nil {
				srv.Close()
				t.Fatal("expected the server to refuse to start")
			}
		})
	}
}

// The remaining checks look inside the database on purpose: "stored only as
// hashes" and "expired rows are purged" cannot be observed through HTTP.

func dumpRows(t *testing.T, e *env, table string) string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT row_to_json(t)::text FROM `+table+` t`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		out.WriteString(row + "\n")
	}
	return out.String()
}

func TestCredentialsAreStoredOnlyAsHashes(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	p := newPKCE()
	code := bot.browserLogin(alice, p).Query().Get("code")

	if rows := dumpRows(t, e, "oauth_authorizations"); !strings.Contains(rows, `"kind":"code"`) ||
		strings.Contains(rows, code) {
		t.Fatalf("authorization code must be stored, and only as a hash:\n%s", rows)
	}

	status, body := bot.exchangeCode(code, p.verifier)
	if status != http.StatusOK {
		t.Fatalf("exchange failed: %d %v", status, body)
	}
	tk := toTokens(t, body)
	if rows := dumpRows(t, e, "oauth_tokens"); rows == "" || strings.Contains(rows, tk.Refresh) {
		t.Fatalf("refresh token must be stored, and only as a hash:\n%s", rows)
	}
}

func TestExpiredCredentialsAreRemovedWhenNewOnesAreWritten(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	bot.login(alice)
	if dumpRows(t, e, "oauth_tokens") == "" {
		t.Fatal("expected a refresh token to be stored")
	}

	e.clock.Advance(8 * 24 * time.Hour) // past the refresh lifetime
	bot.login(bob)

	rows := strings.Split(strings.TrimSpace(dumpRows(t, e, "oauth_tokens")), "\n")
	if len(rows) != 1 {
		t.Fatalf("expected only the fresh refresh token to remain, got:\n%s", strings.Join(rows, "\n"))
	}
}
