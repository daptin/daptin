package resource

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

const restartGenerationKey = "runtime.restart"
const RestartAttemptTable = "restart_attempt"
const RuntimeRestartTopic = "runtime-restart"

var ErrRestartPending = errors.New("runtime restart pending")

// RuntimeRestart compares this process's startup snapshot with the committed
// cluster request. SQL owns the marker; PubSub only wakes the runtime monitor.
type RuntimeRestart struct {
	config *ConfigStore
	db     database.DatabaseConnection
	loaded string
}

// RestartReceipt acknowledges a committed restart request.
type RestartReceipt struct {
	AttemptID string `json:"attempt_id"`
	Status    string `json:"status"`
}

func ParseRestartAttemptID(value string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if len(value) != 36 || err != nil || id == uuid.Nil {
		return uuid.Nil, api2go.NewHTTPError(nil, "attempt_id must be a UUID", http.StatusBadRequest)
	}
	return id, nil
}

func NewRuntimeRestart(db database.DatabaseConnection, config *ConfigStore) (*RuntimeRestart, error) {
	state := &RuntimeRestart{db: db, config: config}
	tx, err := db.Beginx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	state.loaded, err = state.current(tx)
	if err != nil {
		return nil, err
	}
	return state, nil
}
func (s *RuntimeRestart) current(tx *sqlx.Tx) (string, error) {
	value, err := s.config.GetConfigValueFor(restartGenerationKey, "backend", tx)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}
func (s *RuntimeRestart) Request(tx *sqlx.Tx) error {
	return s.config.SetConfigValueFor(restartGenerationKey, uuid.NewString(), "backend", tx)
}

// NotifyRuntimeRestart wakes the monitors. They still wait for a committed marker.
func NotifyRuntimeRestart(pubsub *olric.PubSub) {
	if pubsub == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = pubsub.Publish(ctx, RuntimeRestartTopic, "restart")
}

// RequestAttempt claims an attempt and changes the restart marker in the same
// action transaction. The unique key also covers requests sent to two peers.
func (s *RuntimeRestart) RequestAttempt(attempts *DbResource, id uuid.UUID, user *auth.SessionUser, tx *sqlx.Tx) (RestartReceipt, bool, error) {
	if !canAccessRestartReceipt(user, tx) {
		return RestartReceipt{}, false, api2go.NewHTTPError(nil, "forbidden", http.StatusForbidden)
	}
	if attempts == nil {
		return RestartReceipt{}, false, api2go.NewHTTPError(nil, "restart receipts unavailable", http.StatusServiceUnavailable)
	}
	receipt := RestartReceipt{AttemptID: id.String(), Status: "accepted"}
	model := api2go.NewApi2GoModelWithData(RestartAttemptTable, nil, 0, nil, map[string]interface{}{"attempt_id": receipt.AttemptID})
	request := api2go.Request{PlainRequest: (&http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/api/" + RestartAttemptTable}}).
		WithContext(context.WithValue(context.Background(), "user", user))}
	_, err := attempts.createWithUniqueKey(model, request, tx, "attempt_id")
	if errors.Is(err, errResourceAlreadyExists) {
		ownerID, err := restartAttemptOwner(id, tx, true)
		if err != nil {
			return RestartReceipt{}, false, err
		}
		if ownerID != user.UserId {
			return RestartReceipt{}, false, api2go.NewHTTPError(nil, "restart attempt ID is unavailable", http.StatusConflict)
		}
		return receipt, false, nil
	}
	if err != nil {
		return RestartReceipt{}, false, err
	}
	if err := s.Request(tx); err != nil {
		return RestartReceipt{}, false, err
	}
	return receipt, true, nil
}

func (s *RuntimeRestart) LookupAttempt(id uuid.UUID, user *auth.SessionUser, tx *sqlx.Tx) (RestartReceipt, error) {
	if !canAccessRestartReceipt(user, tx) {
		return RestartReceipt{}, api2go.NewHTTPError(nil, "forbidden", http.StatusForbidden)
	}
	ownerID, err := restartAttemptOwner(id, tx, false)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && ownerID != user.UserId) {
		return RestartReceipt{}, api2go.NewHTTPError(nil, "restart attempt not found", http.StatusNotFound)
	}
	if err != nil {
		return RestartReceipt{}, err
	}
	return RestartReceipt{AttemptID: id.String(), Status: "accepted"}, nil
}

func canAccessRestartReceipt(user *auth.SessionUser, tx *sqlx.Tx) bool {
	if user == nil || user.UserId == 0 {
		return false
	}
	// An action performer can carry temporary administrator membership.
	return slices.Contains(GetUserMembersByGroupNameWithTransaction("administrators", tx), user.UserReferenceId)
}

func (s *RuntimeRestart) CheckTransaction(tx *sqlx.Tx) error {
	current, err := s.current(tx)
	if err != nil {
		return err
	}
	if current != s.loaded {
		return ErrRestartPending
	}
	return nil
}
func (s *RuntimeRestart) Check(ctx context.Context) error {
	starter, ok := s.db.(interface {
		BeginTxx(context.Context, *sql.TxOptions) (*sqlx.Tx, error)
	})
	if !ok {
		return errors.New("database requires context-aware transactions")
	}
	tx, err := starter.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return s.CheckTransaction(tx)
}
