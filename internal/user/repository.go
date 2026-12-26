package user

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/postgres"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrDeleted  = errors.New("account must be restored before changing its status")
)

type PostgresRepository struct {
	q  *db.Queries
	tx postgres.TxRunner
}

func NewPostgresRepository(q *db.Queries, tx postgres.TxRunner) *PostgresRepository {
	return &PostgresRepository{q: q, tx: tx}
}

func (r *PostgresRepository) CreateUser(ctx context.Context, email, passwordHash, username string) (User, error) {
	var user User
	err := postgres.WithTx(ctx, r.tx, func(tx pgx.Tx) error {
		row, err := r.q.WithTx(tx).CreateUser(ctx, db.CreateUserParams{
			Email: email, PasswordHash: passwordHash, Username: username,
		})
		if err != nil {
			return mapDBError(err)
		}
		user, err = mapUser(db.ListUsersRow(row))
		if err != nil {
			return err
		}
		_, err = grantGlobalRole(ctx, tx, row.ID, auth.RoleUser, 0, "system registration")
		return err
	})
	if err != nil {
		return User{}, err
	}
	return user, nil
}

func (r *PostgresRepository) GetUserByEmail(ctx context.Context, email string) (UserWithPassword, error) {
	row, err := r.q.GetUserByEmail(ctx, email)
	if err != nil {
		return UserWithPassword{}, mapDBError(err)
	}
	user, err := mapUser(db.ListUsersRow{
		ID: row.ID, Email: row.Email, Username: row.Username, Bio: row.Bio, Status: row.Status,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, DeletedAt: row.DeletedAt,
	})
	if err != nil {
		return UserWithPassword{}, err
	}
	return UserWithPassword{User: user, PasswordHash: row.PasswordHash}, nil
}

func (r *PostgresRepository) GetUserByID(ctx context.Context, id int64) (User, error) {
	row, err := r.q.GetUserByID(ctx, id)
	if err != nil {
		return User{}, mapDBError(err)
	}
	return mapUser(db.ListUsersRow(row))
}

func (r *PostgresRepository) ListUsers(ctx context.Context, input ListUsersInput) ([]User, int64, error) {
	params := db.ListUsersParams{
		Status: nullableText(input.Status), Keyword: nullableText(input.Keyword),
		Limit: input.PageSize, Offset: int64(input.Page-1) * int64(input.PageSize),
	}
	rows, err := r.q.ListUsers(ctx, params)
	if err != nil {
		return nil, 0, err
	}
	total, err := r.q.CountUsers(ctx, db.CountUsersParams{Status: params.Status, Keyword: params.Keyword})
	if err != nil {
		return nil, 0, err
	}
	users, err := mapUsers(rows)
	return users, total, err
}

func firstUserCursor() *UserCursor {
	return &UserCursor{CreatedAt: time.Date(9999, time.December, 31, 23, 59, 59, 999999999, time.UTC), ID: 1<<63 - 1}
}

func (r *PostgresRepository) ListUsersByCursor(ctx context.Context, input ListUsersInput) ([]User, error) {
	cursor := input.Cursor
	if cursor == nil {
		cursor = firstUserCursor()
	}
	rows, err := r.q.ListUsersByCursor(ctx, db.ListUsersByCursorParams{
		Status:          nullableText(input.Status),
		Keyword:         nullableText(input.Keyword),
		BeforeCreatedAt: pgtype.Timestamptz{Time: cursor.CreatedAt.UTC(), Valid: true},
		BeforeID:        cursor.ID,
		Limit:           input.PageSize,
	})
	if err != nil {
		return nil, err
	}
	return mapUsers(rows)
}

// Decide the transition from a locked row so its audit event always describes
// the write that actually happened, even with concurrent administrative edits.
func (r *PostgresRepository) UpdateUser(ctx context.Context, id int64, input UpdateUserInput, actorID int64) (User, error) {
	var updated User
	err := postgres.WithTx(ctx, r.tx, func(tx pgx.Tx) error {
		q := r.q.WithTx(tx)
		row, err := q.LockUserAccount(ctx, id)
		if err != nil {
			return mapDBError(err)
		}
		current, err := mapUser(db.ListUsersRow(row))
		if err != nil {
			return err
		}
		params, err := updateUserParams(row, input)
		if err != nil {
			return err
		}
		if params.Username == row.Username && params.Bio == row.Bio && params.Status == row.Status && params.Deleted == row.DeletedAt.Valid {
			updated = current
			return nil
		}
		if current.Status == StatusActive && (params.Status == 0 || params.Deleted) {
			root, err := lockGlobalRole(ctx, q, auth.RoleRoot)
			if err != nil {
				return err
			}
			if err := ensureActiveRootRemains(ctx, q, root.ID, id); err != nil {
				return err
			}
		}
		result, err := q.UpdateUserAdminFields(ctx, params)
		if err != nil {
			return mapDBError(err)
		}
		updated, err = mapUser(db.ListUsersRow(result))
		if err != nil {
			return err
		}
		event := statusChangeEvent(actorID, id, current.Status, updated.Status)
		if event == nil {
			event = &audit.Event{ActorUserID: actorID, Action: audit.ActionUserUpdated, ObjectType: audit.ObjectUser, ObjectID: id}
		}
		return audit.Insert(ctx, tx, *event)
	})
	if err != nil {
		return User{}, err
	}
	return updated, nil
}

func updateUserParams(row db.LockUserAccountRow, input UpdateUserInput) (db.UpdateUserAdminFieldsParams, error) {
	p := db.UpdateUserAdminFieldsParams{
		ID: row.ID, Username: row.Username, Bio: row.Bio, Status: row.Status, Deleted: row.DeletedAt.Valid,
	}
	if input.Username != nil {
		p.Username = *input.Username
	}
	if input.Bio != nil {
		p.Bio = pgtype.Text{String: *input.Bio, Valid: *input.Bio != ""}
	}
	if input.Status != nil {
		switch *input.Status {
		case StatusDeleted:
			p.Deleted = true
		case StatusActive:
			// A restore clears only deleted_at. An account that was disabled
			// before deletion needs a separate explicit enable.
			if p.Deleted {
				p.Deleted = false
			} else {
				p.Status = 1
			}
		case StatusDisabled:
			if p.Deleted {
				return p, ErrDeleted
			}
			p.Status = 0
		default:
			return p, errors.New("invalid account status")
		}
	}
	return p, nil
}

func accountStatus(status int16, deleted bool) (string, error) {
	if status != 0 && status != 1 {
		return "", fmt.Errorf("invalid account status %d", status)
	}
	if deleted {
		return StatusDeleted, nil
	}
	if status == 0 {
		return StatusDisabled, nil
	}
	return StatusActive, nil
}

func mapUsers(rows []db.ListUsersRow) ([]User, error) {
	users := make([]User, len(rows))
	for i, row := range rows {
		user, err := mapUser(row)
		if err != nil {
			return nil, err
		}
		users[i] = user
	}
	return users, nil
}

func mapUser(row db.ListUsersRow) (User, error) {
	status, err := accountStatus(row.Status, row.DeletedAt.Valid)
	if err != nil {
		return User{}, err
	}
	return User{
		ID: row.ID, Email: row.Email, Username: row.Username, Bio: row.Bio.String,
		Status: status, CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time,
	}, nil
}

func nullableText(value string) pgtype.Text {
	value = strings.TrimSpace(value)
	return pgtype.Text{String: value, Valid: value != ""}
}

func mapDBError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return ErrConflict
		case "23503":
			return ErrNotFound
		}
	}
	return err
}
