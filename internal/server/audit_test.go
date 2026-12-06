package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type auditEntry struct {
	ID           string         `json:"id"`
	Timestamp    string         `json:"timestamp"`
	ActorUserID  string         `json:"actor_user_id"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	Details      map[string]any `json:"details"`
}

type auditPage struct {
	Entries    []auditEntry `json:"entries"`
	NextCursor string       `json:"next_cursor"`
}

func decodeAuditPage(t *testing.T, res *mcp.CallToolResult) auditPage {
	t.Helper()
	raw, _ := json.Marshal(res.StructuredContent)
	var page auditPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decode audit page %s: %v", raw, err)
	}
	return page
}

// audit reads one page of the audit log as an ADMIN would.
func (e *env) audit(token string, args map[string]any) auditPage {
	e.t.Helper()
	return decodeAuditPage(e.t, e.mustCallTool(token, "list_audit_logs", args))
}

func actionsOf(entries []auditEntry) []string {
	out := make([]string, 0, len(entries))
	for _, en := range entries {
		out = append(out, en.Action)
	}
	return out
}

func TestAdminChangesAreAudited(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	adminTk := bot.login(root)
	aliceID := e.whoami(bot.login(alice).Access).UserID
	rootID := e.whoami(adminTk.Access).UserID

	e.mustCallTool(adminTk.Access, "set_user_role", map[string]any{"user_id": aliceID, "role": "ADMIN"})
	e.mustCallTool(adminTk.Access, "set_user_role", map[string]any{"user_id": aliceID, "role": "USER"})
	e.mustCallTool(adminTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": false})
	e.mustCallTool(adminTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": true})

	// A refused change must not leave a success entry behind.
	res, err := e.callTool(adminTk.Access, "set_user_role", map[string]any{"user_id": rootID, "role": "USER"})
	if got := failureCode(t, res, err); got != "conflict" {
		t.Fatalf("self-demotion code = %q, want conflict", got)
	}

	roles := e.audit(adminTk.Access, map[string]any{"user_id": aliceID, "action": "change_role"}).Entries
	if len(roles) != 2 {
		t.Fatalf("role changes for alice = %d entries, want 2: %+v", len(roles), roles)
	}
	// Newest first: the demotion, then the promotion.
	demotion, promotion := roles[0], roles[1]
	if demotion.Details["from"] != "ADMIN" || demotion.Details["to"] != "USER" {
		t.Errorf("demotion details = %v, want from ADMIN to USER", demotion.Details)
	}
	if promotion.Details["from"] != "USER" || promotion.Details["to"] != "ADMIN" {
		t.Errorf("promotion details = %v, want from USER to ADMIN", promotion.Details)
	}
	for _, en := range roles {
		if en.ActorUserID != rootID || en.ResourceType != "user" || en.ResourceID != aliceID || en.ID == "" || en.Timestamp == "" {
			t.Errorf("entry does not identify actor, target and time: %+v", en)
		}
	}

	status := e.audit(adminTk.Access, map[string]any{"user_id": aliceID}).Entries
	var deactivate, activate *auditEntry
	for i := range status {
		switch status[i].Action {
		case "deactivate_user":
			deactivate = &status[i]
		case "activate_user":
			activate = &status[i]
		}
	}
	if deactivate == nil || deactivate.Details["from_active"] != true || deactivate.Details["to_active"] != false {
		t.Errorf("deactivation entry = %+v, want from_active true to false", deactivate)
	}
	if activate == nil || activate.Details["from_active"] != false || activate.Details["to_active"] != true {
		t.Errorf("activation entry = %+v, want from_active false to true", activate)
	}
}

func TestAuditToolIsForAdminsOnly(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub, bob.Sub))
	bot := e.newOpenBot()
	userTk := bot.login(alice)
	rootTk := bot.login(root)
	bobTk := bot.login(bob)

	if names := toolNames(t, e, userTk.Access); slices.Contains(names, "list_audit_logs") {
		t.Errorf("USER sees %v, the audit tool must be hidden", names)
	}
	if names := toolNames(t, e, rootTk.Access); !slices.Contains(names, "list_audit_logs") {
		t.Errorf("ADMIN sees %v, want list_audit_logs", names)
	}

	res, err := e.callTool(userTk.Access, "list_audit_logs", nil)
	if code := failureCode(t, res, err); code != "forbidden" {
		t.Errorf("USER calling by name: code = %q, want forbidden", code)
	}

	e.mustCallTool(bobTk.Access, "set_user_active", map[string]any{
		"user_id": e.whoami(rootTk.Access).UserID,
		"active":  false,
	})
	if resp := e.rawMCP(rootTk.Access); resp.StatusCode != http.StatusForbidden {
		t.Errorf("deactivated admin MCP status = %d, want 403", resp.StatusCode)
	}
}

func actionSet(entries []auditEntry) map[string]int {
	out := map[string]int{}
	for _, en := range entries {
		out[en.Action]++
	}
	return out
}

func allAudit(t *testing.T, e *env, token string) []auditEntry {
	t.Helper()
	return e.audit(token, map[string]any{"limit": 200}).Entries
}

func TestAuthenticationEventsAreAudited(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	rootID := e.whoami(rootTk.Access).UserID
	aliceTk := bot.login(alice)
	aliceID := e.whoami(aliceTk.Access).UserID
	status, _ := bot.refresh(aliceTk.Refresh)
	if status != http.StatusOK {
		t.Fatalf("refresh status = %d", status)
	}

	aliceActions := actionSet(e.audit(rootTk.Access, map[string]any{"user_id": aliceID}).Entries)
	for _, want := range []string{"create_user", "login", "token_refresh"} {
		if aliceActions[want] != 1 {
			t.Errorf("alice's entries = %v, want one %s", aliceActions, want)
		}
	}
	if aliceActions["change_role"] != 0 {
		t.Errorf("a plain USER must have no role change, got %v", aliceActions)
	}

	login := e.audit(rootTk.Access, map[string]any{"user_id": aliceID, "action": "login"}).Entries[0]
	if login.ActorUserID != aliceID || login.ResourceType != "user" || login.ResourceID != aliceID ||
		login.Details["client_id"] != bot.clientID {
		t.Errorf("login entry = %+v", login)
	}

	// A configured ADMIN gets the role from configuration, recorded with the system as actor.
	grant := e.audit(rootTk.Access, map[string]any{"user_id": rootID, "action": "change_role"}).Entries
	if len(grant) != 1 || grant[0].ActorUserID != "" || grant[0].Details["source"] != "configuration" ||
		grant[0].Details["from"] != "USER" || grant[0].Details["to"] != "ADMIN" {
		t.Errorf("configured role grant = %+v", grant)
	}

	registered := e.audit(rootTk.Access, map[string]any{"action": "register_client"}).Entries
	if len(registered) != 1 || registered[0].ActorUserID != "" || registered[0].ResourceType != "oauth_client" ||
		registered[0].ResourceID != bot.clientID {
		t.Errorf("client registration = %+v", registered)
	}
}

func TestRefusedAttemptsAreAudited(t *testing.T) {
	t.Run("a deactivated user", func(t *testing.T) {
		e := newEnv(t, withAdmins(root.Sub))
		bot := e.newOpenBot()
		rootTk := bot.login(root)
		aliceTk := bot.login(alice)
		aliceID := e.whoami(aliceTk.Access).UserID
		e.mustCallTool(rootTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": false})

		if resp := e.rawMCP(aliceTk.Access); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("MCP status = %d, want 403", resp.StatusCode)
		}
		if status, _ := bot.refresh(aliceTk.Refresh); status != http.StatusBadRequest {
			t.Fatalf("refresh status = %d, want 400", status)
		}
		if loc := bot.browserLogin(alice, newPKCE()); loc.Query().Get("error") != "access_denied" {
			t.Fatalf("login redirect = %s", loc)
		}

		got := actionSet(e.audit(rootTk.Access, map[string]any{"user_id": aliceID}).Entries)
		for _, want := range []string{"request_refused", "token_refresh_refused", "login_refused"} {
			if got[want] != 1 {
				t.Errorf("entries for the deactivated user = %v, want one %s", got, want)
			}
		}
	})

	t.Run("a Google sign-in that fails verification", func(t *testing.T) {
		e := newEnv(t, withAdmins(root.Sub))
		bot := e.newOpenBot()
		rootTk := bot.login(root)

		e.google.mu.Lock()
		e.google.mutateClaims = func(c jwt.MapClaims) { c["aud"] = "some-other-client" }
		e.google.mu.Unlock()
		if loc := bot.browserLogin(alice, newPKCE()); loc.Query().Get("error") != "access_denied" {
			t.Fatalf("login redirect = %s", loc)
		}

		failed := e.audit(rootTk.Access, map[string]any{"action": "login_failed"}).Entries
		if len(failed) != 1 || failed[0].ActorUserID != "" || failed[0].ResourceType != "login_attempt" ||
			failed[0].Details["reason"] != "google_verification_failed" {
			t.Errorf("login_failed entries = %+v", failed)
		}
	})
}

func TestAnonymousGarbageIsNotAudited(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	before := len(allAudit(t, e, rootTk.Access))

	e.rawMCP("not-a-jwt")
	e.rawMCP(e.forgeToken(jwt.SigningMethodHS256, []byte("a-completely-different-signing-key!"), nil))
	e.rawMCP("")
	bot.refresh("no-such-refresh-token")
	bot.exchangeCode("no-such-code", newPKCE().verifier)
	for _, path := range []string{
		"/authorize?client_id=nope&response_type=code",
		"/oauth/google/callback?state=unknown&code=x",
	} {
		resp, err := http.Get(e.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	if after := len(allAudit(t, e, rootTk.Access)); after != before {
		t.Fatalf("anonymous garbage created %d audit entries, want none", after-before)
	}
}

func TestAuditEntriesNeverContainCredentials(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	p := newPKCE()
	code := bot.browserLogin(root, p).Query().Get("code")
	status, body := bot.exchangeCode(code, p.verifier)
	if status != http.StatusOK {
		t.Fatalf("exchange failed: %d %v", status, body)
	}
	rootTk := toTokens(t, body)
	aliceTk := bot.login(alice)
	status, body = bot.refresh(aliceTk.Refresh)
	if status != http.StatusOK {
		t.Fatalf("refresh failed: %d %v", status, body)
	}
	renewed := toTokens(t, body)

	raw, _ := json.Marshal(allAudit(t, e, rootTk.Access))
	logged := string(raw)
	for name, secret := range map[string]string{
		"access token":         rootTk.Access,
		"alice access token":   aliceTk.Access,
		"refresh token":        rootTk.Refresh,
		"alice refresh token":  aliceTk.Refresh,
		"renewed access":       renewed.Access,
		"renewed refresh":      renewed.Refresh,
		"authorization code":   code,
		"pkce verifier":        p.verifier,
		"google client secret": googleClientSecret,
		"signing key":          string(testSigningKey),
		"an email address":     "@example.com",
	} {
		if strings.Contains(logged, secret) {
			t.Errorf("audit entries contain %s", name)
		}
	}
}

func TestAuditEntriesSurviveARestart(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	before := actionSet(allAudit(t, e, rootTk.Access))

	e.restart()

	if after := actionSet(allAudit(t, e, rootTk.Access)); !maps.Equal(before, after) {
		t.Fatalf("entries after a restart = %v, want %v", after, before)
	}
}

func TestAuditListFilters(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	aliceID := e.whoami(bot.login(alice).Access).UserID
	bobID := e.whoami(bot.login(bob).Access).UserID

	t0 := e.clock.Now()
	for range 3 {
		e.clock.Advance(time.Second)
		e.mustCallTool(rootTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": false})
		e.clock.Advance(time.Second)
		e.mustCallTool(rootTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": true})
	}
	e.clock.Advance(time.Second)
	e.mustCallTool(rootTk.Access, "set_user_role", map[string]any{"user_id": bobID, "role": "ADMIN"})

	count := func(args map[string]any) int { return len(e.audit(rootTk.Access, args).Entries) }
	at := func(seconds int) string {
		return t0.Add(time.Duration(seconds) * time.Second).UTC().Format(time.RFC3339)
	}

	if got := count(map[string]any{"action": "deactivate_user"}); got != 3 {
		t.Errorf("action filter = %d, want 3", got)
	}
	// Alice acted in nothing but was the target of six status changes plus her own sign-in events.
	if got := count(map[string]any{"user_id": aliceID, "action": "activate_user"}); got != 3 {
		t.Errorf("user + action filter = %d, want 3", got)
	}
	if got := count(map[string]any{"user_id": bobID, "action": "change_role"}); got != 1 {
		t.Errorf("bob's role change = %d, want 1", got)
	}
	// Root acted in every administrative change.
	rootID := e.whoami(rootTk.Access).UserID
	if got := count(map[string]any{"user_id": rootID, "action": "deactivate_user"}); got != 3 {
		t.Errorf("entries the actor acted in = %d, want 3", got)
	}
	// Changes happened at t0+1 .. t0+6; inclusive bounds.
	if got := count(map[string]any{"action": "deactivate_user", "from": at(3), "to": at(5)}); got != 2 { // t0+3, t0+5
		t.Errorf("time range filter = %d, want 2", got)
	}
	if got := count(map[string]any{"action": "deactivate_user", "from": at(100)}); got != 0 {
		t.Errorf("a range in the future = %d, want 0", got)
	}

	// Newest first.
	entries := e.audit(rootTk.Access, map[string]any{"limit": 200}).Entries
	for i := 1; i < len(entries); i++ {
		if entries[i-1].Timestamp < entries[i].Timestamp {
			t.Fatalf("entries are not newest first at %d: %s before %s", i, entries[i-1].Timestamp, entries[i].Timestamp)
		}
	}
}

func TestAuditPaginationIsStableAndBounded(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	aliceID := e.whoami(bot.login(alice).Access).UserID
	for range 30 { // 60 entries, more than the default page
		e.clock.Advance(time.Second)
		e.mustCallTool(rootTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": false})
		e.clock.Advance(time.Second)
		e.mustCallTool(rootTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": true})
	}

	first := e.audit(rootTk.Access, nil)
	if len(first.Entries) != 50 || first.NextCursor == "" {
		t.Fatalf("default page = %d entries, next %q; want 50 and a cursor", len(first.Entries), first.NextCursor)
	}
	everything := e.audit(rootTk.Access, map[string]any{"limit": 200})
	if everything.NextCursor != "" || len(everything.Entries) < 60 {
		t.Fatalf("one big page = %d entries, next %q", len(everything.Entries), everything.NextCursor)
	}

	// Page through with a small limit; a new entry arrives after the first page.
	var seen []string
	cursor := ""
	for page := 0; ; page++ {
		if page > 30 {
			t.Fatal("paging never ended: the cursor is not advancing")
		}
		args := map[string]any{"limit": 7}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := e.audit(rootTk.Access, args)
		for _, en := range res.Entries {
			seen = append(seen, en.ID)
		}
		if page == 0 {
			e.clock.Advance(time.Second)
			e.mustCallTool(rootTk.Access, "set_user_role", map[string]any{"user_id": aliceID, "role": "ADMIN"})
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}

	var want []string
	for _, en := range everything.Entries {
		want = append(want, en.ID)
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("paging yielded %d entries, want the same %d in the same order as one big page", len(seen), len(want))
	}
}

func TestAuditListRejectsInvalidInput(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)

	cases := map[string]map[string]any{
		"malformed user id":   {"user_id": "not-a-uuid"},
		"malformed action":    {"action": "Change Role!"},
		"malformed from":      {"from": "yesterday"},
		"malformed to":        {"to": "2026-13-45"},
		"from after to":       {"from": "2026-02-01T00:00:00Z", "to": "2026-01-01T00:00:00Z"},
		"garbage cursor":      {"cursor": "garbage"},
		"cursor with no data": {"cursor": "e30"},
		"limit above the max": {"limit": 201},
		"negative limit":      {"limit": -1},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := e.callTool(rootTk.Access, "list_audit_logs", args)
			if got := failureCode(t, res, err); got != "invalid_argument" {
				t.Errorf("code = %q, want invalid_argument", got)
			}
		})
	}
}

func TestAuditRetentionWindowHidesOldEntries(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	bot.login(root) // creates the root account: a create_user entry at t0

	e.clock.Advance(364 * 24 * time.Hour)
	rootTk := bot.login(root) // tokens have long expired
	if got := e.audit(rootTk.Access, map[string]any{"action": "create_user"}).Entries; len(got) != 1 {
		t.Fatalf("an entry 364 days old must still be visible, got %d", len(got))
	}

	e.clock.Advance(2 * 24 * time.Hour)
	rootTk = bot.login(root)
	if got := e.audit(rootTk.Access, map[string]any{"action": "create_user"}).Entries; len(got) != 0 {
		t.Fatalf("an entry 366 days old must not be returned, got %+v", got)
	}
	if got := e.audit(rootTk.Access, map[string]any{"action": "login"}).Entries; len(got) == 0 {
		t.Fatal("recent entries must still be returned")
	}
}

func TestAdminChangeIsRolledBackWhenItsAuditEntryCannotBeWritten(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	aliceTk := bot.login(alice)
	aliceID := e.whoami(aliceTk.Access).UserID

	// Make the audit write impossible, on purpose, to prove atomicity.
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `DROP TABLE audit_logs`); err != nil {
		t.Fatal(err)
	}

	for name, call := range map[string]func() (*mcp.CallToolResult, error){
		"deactivation": func() (*mcp.CallToolResult, error) {
			return e.callTool(rootTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": false})
		},
		"promotion": func() (*mcp.CallToolResult, error) {
			return e.callTool(rootTk.Access, "set_user_role", map[string]any{"user_id": aliceID, "role": "ADMIN"})
		},
	} {
		res, err := call()
		if code := failureCode(t, res, err); code != "internal" {
			t.Errorf("%s without an audit table: code = %q, want internal", name, code)
		}
	}

	got := userNamed(t, usersFrom(t, e.mustCallTool(rootTk.Access, "list_users", nil)), "Alice")
	if !got.Active || got.Role != "USER" {
		t.Fatalf("a change whose audit entry failed must not have happened, alice = %+v", got)
	}
}

func TestConcurrentAdminChangesProduceDistinctEntries(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	targets := map[string]bool{}
	for i := range 6 {
		who := identity{Sub: fmt.Sprintf("google-sub-user-%d", i), Email: fmt.Sprintf("u%d@example.com", i), Name: fmt.Sprintf("User %d", i)}
		targets[e.whoami(bot.login(who).Access).UserID] = true
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(targets))
	for id := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := e.callTool(rootTk.Access, "set_user_active", map[string]any{"user_id": id, "active": false})
			if err != nil || res.IsError {
				errs <- fmt.Errorf("deactivating %s: %v %+v", id, err, res)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	entries := e.audit(rootTk.Access, map[string]any{"action": "deactivate_user", "limit": 200}).Entries
	ids, resources := map[string]bool{}, map[string]bool{}
	for _, en := range entries {
		ids[en.ID] = true
		resources[en.ResourceID] = true
	}
	if len(entries) != len(targets) || len(ids) != len(targets) || !maps.Equal(resources, targets) {
		t.Fatalf("got %d entries (%d distinct) for %d targets", len(entries), len(ids), len(targets))
	}
}

func TestAuditUserFilterAcceptsAnyFormOfTheUserID(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	aliceID := e.whoami(bot.login(alice).Access).UserID
	e.mustCallTool(rootTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": false})

	want := len(e.audit(rootTk.Access, map[string]any{"user_id": aliceID}).Entries)
	if want < 3 { // create_user, login and the deactivation done to her
		t.Fatalf("expected at least 3 entries for alice, got %d", want)
	}
	for name, form := range map[string]string{
		"upper case": strings.ToUpper(aliceID),
		"braced":     "{" + aliceID + "}",
		"urn":        "urn:uuid:" + aliceID,
	} {
		if got := len(e.audit(rootTk.Access, map[string]any{"user_id": form}).Entries); got != want {
			t.Errorf("%s form of the user id returned %d entries, want %d", name, got, want)
		}
	}
}

func TestAuthenticationEventsAreBestEffort(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	tk := bot.login(alice)

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `DROP TABLE audit_logs`); err != nil {
		t.Fatal(err)
	}

	// Signing in again and renewing a token still work: only administrative
	// changes and account provisioning fail closed.
	if status, body := bot.refresh(tk.Refresh); status != http.StatusOK {
		t.Fatalf("refresh without an audit table failed: %d %v", status, body)
	}
	if got := e.whoami(bot.login(alice).Access); got.DisplayName != "Alice" {
		t.Fatalf("sign-in without an audit table gave %+v", got)
	}
}

func TestAuditEntriesCannotBeUpdated(t *testing.T) {
	e := newEnv(t)
	e.newOpenBot().login(alice) // writes entries

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `UPDATE audit_logs SET action = 'tampered'`); err == nil {
		t.Fatal("the database must refuse to rewrite an audit entry")
	}
}

func TestDeletingAUserWithAuditHistoryIsRefused(t *testing.T) {
	e := newEnv(t)
	e.newOpenBot().login(alice)

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `DELETE FROM users`); err == nil {
		t.Fatal("deleting a user must not silently detach or erase their audit history")
	}
}
