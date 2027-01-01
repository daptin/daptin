package resource

import (
	"context"
	stdjson "encoding/json"
	"net/http"
	"net/url"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// BroadcastTrack is the bounded media identity parsed from an SDP offer.
// It supplies no ownership, permission or account information.
type BroadcastTrack struct{ ID, Kind string }

func (s *RTCService) dispatch(ctx context.Context, user *auth.SessionUser, table, name string, attrs map[string]interface{}, tx *sqlx.Tx) ([]actionresponse.ActionResponse, error) {
	crud := s.cruds[table]
	if crud == nil {
		return nil, rtcError(400, "RTC action resource unavailable")
	}
	req := api2go.Request{PlainRequest: (&http.Request{Method: "POST", URL: &url.URL{Path: "/action/" + table + "/" + name}}).WithContext(context.WithValue(ctx, "user", user))}
	raw, err := stdjson.Marshal(map[string]interface{}{"attributes": attrs})
	if err != nil {
		return nil, err
	}
	return crud.HandleActionRequest(actionresponse.ActionRequest{Type: table, Action: name, Attributes: attrs, RawBodyBytes: raw, RawBodyString: string(raw)}, req, tx)
}
func rtcActionReference(responses []actionresponse.ActionResponse) (string, error) {
	for _, response := range responses {
		if attrs, ok := response.Attributes.(map[string]interface{}); ok {
			if ref := daptinid.InterfaceToDIR(attrs["reference_id"]); ref != daptinid.NullReferenceId {
				return ref.String(), nil
			}
		}
	}
	return "", rtcError(500, "RTC action did not return a resource")
}

// BroadcastAdmit composes the same join/publish/subscribe actions as all other
// surfaces, in one committed admission transaction before SDP/ICE network work.
func (s *RTCService) BroadcastAdmit(ctx context.Context, active *auth.SessionUser, protocol, source string, tracks []BroadcastTrack) (RTCSession, error) {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return RTCSession{}, err
	}
	defer tx.Rollback()
	user, err := s.user(active, tx)
	if err != nil {
		return RTCSession{}, err
	}
	ref, err := rtcReference(source)
	if err != nil {
		return RTCSession{}, err
	}
	room := ref
	if protocol == "whep" {
		stream, err := s.stream(ref, user, tx)
		if err != nil {
			return RTCSession{}, err
		}
		if len(tracks) != 1 || tracks[0].Kind != stream.Kind || stream.State != "published" {
			return RTCSession{}, rtcError(422, "WHEP requires an offered track matching the publication")
		}
		row, err := s.row("rtc_stream", ref, tx)
		if err != nil {
			return RTCSession{}, err
		}
		id, err := ResourceRowInt64(row["rtc_room_id"])
		if err != nil {
			return RTCSession{}, err
		}
		room, err = GetIdToReferenceIdWithTransaction("rtc_room", id, tx)
		if err != nil {
			return RTCSession{}, err
		}
	} else if protocol != "whip" || len(tracks) < 1 || len(tracks) > 2 {
		return RTCSession{}, rtcError(400, "invalid broadcast admission")
	}
	response, err := s.dispatch(ctx, user, "rtc_room", "join", map[string]interface{}{"rtc_room_id": room.String(), "request_id": uuid.NewString()}, tx)
	if err != nil {
		return RTCSession{}, err
	}
	session, err := rtcActionReference(response)
	if err != nil {
		return RTCSession{}, err
	}
	if protocol == "whep" {
		_, err = s.dispatch(ctx, user, "rtc_session", "subscribe", map[string]interface{}{"rtc_session_id": session, "stream_id": source}, tx)
	} else {
		for _, track := range tracks {
			_, err = s.dispatch(ctx, user, "rtc_session", "publish", map[string]interface{}{"rtc_session_id": session, "track_id": track.ID, "kind": track.Kind}, tx)
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		return RTCSession{}, err
	}
	row, err := s.row("rtc_session", daptinid.InterfaceToDIR(session), tx)
	if err != nil {
		return RTCSession{}, err
	}
	// A concurrent first admission may choose another runtime after the
	// entry node's read-only route lookup. Roll back this attempt so a retry
	// routes normally, without leaving a second session or reservation.
	if row["node_id"] != s.node {
		return RTCSession{}, rtcError(409, "RTC room owner changed; retry broadcast admission")
	}
	if err = tx.Commit(); err != nil {
		return RTCSession{}, err
	}
	return s.session(row, user), nil
}
func (s *RTCService) BroadcastClose(ctx context.Context, session string, active *auth.SessionUser) error {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ref, err := rtcReference(session)
	if err != nil {
		return err
	}
	_, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return err
	}
	if _, err = s.dispatch(ctx, user, "rtc_session", "close", map[string]interface{}{"rtc_session_id": session}, tx); err != nil {
		return err
	}
	return tx.Commit()
}
