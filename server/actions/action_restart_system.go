package actions

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
)

// Restart authorization belongs to the action definition, like other trusted
// backend outcomes. The process owner handles readiness, drain, and replacement.
type restartSystemActionPerformer struct {
	restart  *resource.RuntimeRestart
	attempts *resource.DbResource
	pubsub   *olric.PubSub
}

func (d *restartSystemActionPerformer) Name() string {
	return "__restart"
}

func (d *restartSystemActionPerformer) DoAction(_ actionresponse.Outcome, fields map[string]interface{}, tx *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	if value := fields["attempt_id"]; value != nil && value != "" {
		text, ok := value.(string)
		if !ok {
			return nil, nil, []error{api2go.NewHTTPError(nil, "attempt_id must be a UUID", http.StatusBadRequest)}
		}
		id, err := resource.ParseRestartAttemptID(text)
		if err != nil {
			return nil, nil, []error{err}
		}
		caller, _ := fields["sessionUser"].(*auth.SessionUser)
		receipt, requested, err := d.restart.RequestAttempt(d.attempts, id, caller, tx)
		if err != nil {
			return nil, nil, []error{err}
		}
		responseType := "restart.accepted"
		if requested {
			resource.NotifyRuntimeRestart(d.pubsub)
			responseType = "Restart"
		}
		return nil, []actionresponse.ActionResponse{resource.NewActionResponse(responseType, receipt)}, nil
	}

	if err := d.restart.Request(tx); err != nil {
		return nil, nil, []error{err}
	}
	resource.NotifyRuntimeRestart(d.pubsub)
	return nil, []actionresponse.ActionResponse{{ResponseType: "Restart"}}, nil
}

func NewRestartSystemPerformer(restart *resource.RuntimeRestart, attempts *resource.DbResource, pubsub *olric.PubSub) (actionresponse.ActionPerformerInterface, error) {
	if restart == nil {
		return nil, errors.New("runtime restart service is required")
	}
	return &restartSystemActionPerformer{restart: restart, attempts: attempts, pubsub: pubsub}, nil
}

type restartAttemptStatusPerformer struct {
	restart *resource.RuntimeRestart
}

func NewRestartAttemptStatusPerformer(restart *resource.RuntimeRestart) actionresponse.ActionPerformerInterface {
	return &restartAttemptStatusPerformer{restart: restart}
}

func (d *restartAttemptStatusPerformer) Name() string {
	return "restart.attempt.status"
}

func (d *restartAttemptStatusPerformer) DoAction(_ actionresponse.Outcome, fields map[string]interface{}, tx *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	value, _ := fields["attempt_id"].(string)
	id, err := resource.ParseRestartAttemptID(value)
	if err != nil {
		return nil, nil, []error{err}
	}
	user, _ := fields["sessionUser"].(*auth.SessionUser)
	receipt, err := d.restart.LookupAttempt(id, user, tx)
	if err != nil {
		return nil, nil, []error{err}
	}
	return nil, []actionresponse.ActionResponse{resource.NewActionResponse("restart.accepted", receipt)}, nil
}

// Every node observes the same committed SQL marker. PubSub reduces latency;
// polling also observes requests committed after their notification was sent.
func MonitorRuntimeRestart(ctx context.Context, state *resource.RuntimeRestart, pubsub *olric.PubSub, requests chan<- struct{}) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		subscription := pubsub.Subscribe(ctx, resource.RuntimeRestartTopic)
		defer subscription.Close()
		events := subscription.Channel()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			checkCtx, stop := context.WithTimeout(ctx, time.Second)
			err := state.Check(checkCtx)
			stop()
			if errors.Is(err, resource.ErrRestartPending) {
				select {
				case requests <- struct{}{}:
				case <-ctx.Done():
				}
				return
			}
			if err != nil && ctx.Err() == nil {
				log.WithError(err).Error("check runtime restart request")
			}
			select {
			case <-ctx.Done():
				return
			case _, open := <-events:
				if !open {
					events = nil
				}
			case <-ticker.C:
			}
		}
	}()
	return cancel, done
}
