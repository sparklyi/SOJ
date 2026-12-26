package auth

import (
	"fmt"
	"regexp"
)

type Role string

// Permission is a site permission code. The auth package owns the type only so
// an Actor can carry the resolved permission set; the directory that defines the
// codes lives in internal/authz, which must not be imported here (authz imports
// auth, so the dependency only runs one way).
type Permission string

// These two system codes identify registration and emergency access policy.
// Authorization itself uses database grants, including for the emergency role.
const (
	RoleUser Role = "user"
	RoleRoot Role = "root"
)

type Actor struct {
	UserID int64
	Roles  []Role
	// Permissions is the permission set resolved for this request. It is filled
	// by the middleware from the database on every request; authorization is a
	// membership check against it. An Actor with no Permissions is an Actor with
	// no permissions (fail closed), never one whose roles are re-expanded.
	Permissions []Permission
	RequestID   string
}

func Anonymous(requestID string) Actor {
	return Actor{RequestID: requestID}
}

var roleCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// ParseRole checks the code format only. Existence and scope come from roles.
func ParseRole(value string) (Role, error) {
	if !roleCode.MatchString(value) {
		return "", fmt.Errorf("invalid role code %q", value)
	}
	return Role(value), nil
}

func (a Actor) Authenticated() bool {
	return a.UserID > 0
}
