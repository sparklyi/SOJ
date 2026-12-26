// Package audit records administrative actions in the transaction that made the change.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"SOJ/internal/auth"
	"SOJ/internal/authz"

	"github.com/jackc/pgx/v5/pgconn"
)

type Action string

const (
	ActionUserRoleGranted        Action = "user.role.granted"
	ActionUserRoleRevoked        Action = "user.role.revoked"
	ActionUserDisabled           Action = "user.disabled"
	ActionUserEnabled            Action = "user.enabled"
	ActionUserDeleted            Action = "user.deleted"
	ActionUserRestored           Action = "user.restored"
	ActionUserUpdated            Action = "user.updated"
	ActionLanguageEnabled        Action = "language.enabled"
	ActionLanguageDisabled       Action = "language.disabled"
	ActionProblemArchived        Action = "problem.archived"
	ActionProblemRestored        Action = "problem.restored"
	ActionContestArchived        Action = "contest.archived"
	ActionContestRoleGranted     Action = "contest.role.granted"
	ActionContestRoleRevoked     Action = "contest.role.revoked"
	ActionRolePermissionsUpdated Action = "role.permissions.updated"
)

type ObjectType string

const (
	ObjectUser     ObjectType = "user"
	ObjectLanguage ObjectType = "language"
	ObjectProblem  ObjectType = "problem"
	ObjectContest  ObjectType = "contest"
	ObjectRole     ObjectType = "role"
)

// The indices are the stable audit_events.object_type values.
var objectTypes = [...]ObjectType{1: ObjectUser, 2: ObjectRole, 3: ObjectProblem, 4: ObjectContest, 5: ObjectLanguage}

func (o ObjectType) code() int16 {
	return int16(slices.Index(objectTypes[:], o))
}

func (o ObjectType) Valid() bool {
	return o.code() > 0
}

var actionTargets = map[Action]ObjectType{
	ActionUserRoleGranted:        ObjectUser,
	ActionUserRoleRevoked:        ObjectUser,
	ActionUserDisabled:           ObjectUser,
	ActionUserEnabled:            ObjectUser,
	ActionUserDeleted:            ObjectUser,
	ActionUserRestored:           ObjectUser,
	ActionUserUpdated:            ObjectUser,
	ActionLanguageEnabled:        ObjectLanguage,
	ActionLanguageDisabled:       ObjectLanguage,
	ActionProblemArchived:        ObjectProblem,
	ActionProblemRestored:        ObjectProblem,
	ActionContestArchived:        ObjectContest,
	ActionContestRoleGranted:     ObjectContest,
	ActionContestRoleRevoked:     ObjectContest,
	ActionRolePermissionsUpdated: ObjectRole,
}

func (a Action) Valid() bool {
	_, ok := actionTargets[a]
	return ok
}

// ActorUserID is zero only for the initial role assigned during registration.
// Permission changes use native arrays in JSON, separate from scalar metadata.
type Event struct {
	ActorUserID        int64
	Action             Action
	ObjectType         ObjectType
	ObjectID           int64
	Reason             string
	Metadata           map[string]string
	AddedPermissions   []string
	RemovedPermissions []string
}

type Execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func Insert(ctx context.Context, db Execer, event Event) error {
	if err := event.validate(); err != nil {
		return err
	}
	fields := make(map[string]any, len(event.Metadata)+2)
	for key, value := range event.Metadata {
		fields[key] = value
	}
	if event.Action == ActionRolePermissionsUpdated {
		fields["added"] = append([]string{}, event.AddedPermissions...)
		fields["removed"] = append([]string{}, event.RemovedPermissions...)
	}
	metadata, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("encode audit metadata: %w", err)
	}
	var actorID any
	if event.ActorUserID > 0 {
		actorID = event.ActorUserID
	}
	_, err = db.Exec(ctx, `
		INSERT INTO audit_events (actor_user_id, action, object_type, object_id, reason, metadata)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6)
	`, actorID, string(event.Action), event.ObjectType.code(), event.ObjectID, event.Reason, metadata)
	return err
}

func (e Event) validate() error {
	if !e.Action.Valid() || actionTargets[e.Action] != e.ObjectType || e.ObjectID <= 0 {
		return errors.New("invalid audit action or target")
	}
	registration := e.Action == ActionUserRoleGranted && e.Metadata["role"] == string(auth.RoleUser)
	if e.ActorUserID < 0 || (e.ActorUserID == 0 && !registration) {
		return errors.New("invalid audit actor")
	}
	if !utf8.ValidString(e.Reason) || strings.ContainsRune(e.Reason, 0) || utf8.RuneCountInString(e.Reason) > 500 {
		return errors.New("invalid audit reason")
	}
	if e.Action != ActionRolePermissionsUpdated && (e.AddedPermissions != nil || e.RemovedPermissions != nil) {
		return errors.New("unexpected audit permission change")
	}
	// Never serialize arbitrary request fields. Check keys and their expected
	// values before allowing them into the permanent audit log.
	switch e.Action {
	case ActionUserRoleGranted, ActionUserRoleRevoked, ActionRolePermissionsUpdated:
		if _, err := auth.ParseRole(e.Metadata["role"]); err != nil || len(e.Metadata) != 1 {
			return errors.New("invalid audit role metadata")
		}
		for _, codes := range [][]string{e.AddedPermissions, e.RemovedPermissions} {
			for _, code := range codes {
				if _, ok := authz.Lookup(authz.Permission(code)); !ok {
					return errors.New("invalid audit permission")
				}
			}
		}
	case ActionContestRoleGranted, ActionContestRoleRevoked:
		userID, err := strconv.ParseInt(e.Metadata["user_id"], 10, 64)
		if err != nil || userID <= 0 || len(e.Metadata) != 2 {
			return errors.New("invalid contest role metadata")
		}
		if _, err := auth.ParseRole(e.Metadata["role"]); err != nil {
			return errors.New("invalid contest role code")
		}
	case ActionProblemArchived:
		if len(e.Metadata) == 0 {
			return nil
		}
		if len(e.Metadata) != 1 || !slices.Contains([]string{"draft", "in_review", "changes_requested", "published"}, e.Metadata["previous_status"]) {
			return errors.New("invalid problem archive metadata")
		}
	default:
		if len(e.Metadata) != 0 {
			return errors.New("unexpected audit metadata")
		}
	}
	return nil
}
