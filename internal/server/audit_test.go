package server_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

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
