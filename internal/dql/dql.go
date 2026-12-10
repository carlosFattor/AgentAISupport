// Package dql builds pieces of Dynatrace Query Language text from values that
// are not ours, so a name chosen by an ADMIN or an id read from a tenant can
// never change the shape of a query.
package dql

import (
	"errors"
	"regexp"
	"strings"
)

// String returns s as a double-quoted DQL string literal.
func String(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + r.Replace(s) + `"`
}

var entityID = regexp.MustCompile(`^[A-Z_]+-[0-9A-F]{16}$`)

// IsEntityID reports whether s is shaped like a Dynatrace entity id.
func IsEntityID(s string) bool { return entityID.MatchString(s) }

// EntityIDs returns an array(...) expression of Dynatrace entity ids. It
// refuses anything that is not shaped like an id, so ids read from query
// results cannot smuggle DQL into a later query.
func EntityIDs(ids []string) (string, error) {
	quoted := make([]string, 0, len(ids))
	for _, id := range ids {
		if !entityID.MatchString(id) {
			return "", errors.New("a value is not shaped like a Dynatrace entity id")
		}
		quoted = append(quoted, `"`+id+`"`)
	}
	return "array(" + strings.Join(quoted, ", ") + ")", nil
}
