package submission

import (
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

// Inspect permission is global. Ownership and scoped contest grants are
// evaluated separately for the particular submission.
func canInspectSubmissions(actor auth.Actor) bool {
	return authz.Authorize(authz.NewSubject(actor), authz.PermissionJudgeInspect) == nil
}
