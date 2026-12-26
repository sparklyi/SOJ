package auth

import (
	"strings"
	"testing"
)

func TestParseRole(t *testing.T) {
	tests := map[string]Role{
		"user":                  RoleUser,
		"author":                "author",
		"reviewer":              "reviewer",
		"operator":              "operator",
		"admin":                 "admin",
		"root":                  RoleRoot,
		"school_judge2":         "school_judge2",
		strings.Repeat("x", 64): Role(strings.Repeat("x", 64)),
	}

	for input, want := range tests {
		got, err := ParseRole(input)
		if err != nil {
			t.Fatalf("ParseRole(%q) error = %v", input, err)
		}
		if got != want {
			t.Fatalf("ParseRole(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestOnlyPositiveUserIDsAuthenticate(t *testing.T) {
	for _, id := range []int64{-1, 0, 1} {
		actor := Actor{UserID: id, Roles: []Role{"admin"}}
		if actor.Authenticated() != (id > 0) {
			t.Fatalf("unexpected authentication for %d", id)
		}
	}
}

func TestParseRoleRejectsInvalidCode(t *testing.T) {
	for _, value := range []string{"", "_staff", "9author", "Admin", "staff ", "team-lead", "ä", strings.Repeat("x", 65)} {
		if _, err := ParseRole(value); err == nil {
			t.Fatalf("accepted invalid role code %q", value)
		}
	}
}
