package dql_test

import (
	"testing"

	"github.com/carlosFattor/AgentAISupport/internal/dql"
)

func TestStringKeepsAnyValueInsideTheLiteral(t *testing.T) {
	tests := map[string]string{
		"plain":            `"plain"`,
		`a"b`:              `"a\"b"`,
		`a\b`:              `"a\\b"`,
		`x" | fetch logs`:  `"x\" | fetch logs"`,
		"line\nbreak":      `"line\nbreak"`,
		`ends with slash\`: `"ends with slash\\"`,
	}
	for in, want := range tests {
		if got := dql.String(in); got != want {
			t.Errorf("String(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestEntityIDsRefusesAnythingThatIsNotAnID(t *testing.T) {
	got, err := dql.EntityIDs([]string{"SERVICE-00000000000000A1", "PROCESS_GROUP-00000000000000B1"})
	if err != nil || got != `array("SERVICE-00000000000000A1", "PROCESS_GROUP-00000000000000B1")` {
		t.Errorf("got %s, %v", got, err)
	}
	for _, bad := range []string{`SERVICE-1"), fetch logs`, "SERVICE-00000000000000a1", "service-00000000000000A1", "SERVICE-", ""} {
		if _, err := dql.EntityIDs([]string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
