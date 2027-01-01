// Package media composes RTC evidence and file media with Daptin actions,
// resource permissions and the existing LLM gateway. exchange_run owns delivery.
package media

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/llm"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/rtc"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type Service struct {
	store    *resource.MediaStore
	rtc      func() *rtc.Service
	gateway  *llm.Gateway
	config   Config
	locks    olric.DMap
	mu       sync.Mutex
	stopping bool
	active   map[string]context.CancelFunc
	workers  sync.WaitGroup
	lifetime context.Context
	shutdown context.CancelFunc
}

func New(cruds map[string]*resource.DbResource, transport func() *rtc.Service, gateway *llm.Gateway, cache *olric.ClusterClient, config Config) (*Service, error) {
	locks, err := cache.NewDMap("media-jobs")
	if err != nil {
		return nil, err
	}
	lifetime, shutdown := context.WithCancel(context.Background())
	return &Service{lifetime: lifetime, shutdown: shutdown, store: resource.NewMediaStore(cruds), rtc: transport, gateway: gateway, locks: locks, config: config, active: map[string]context.CancelFunc{}}, nil
}
func (s *Service) Quiesce() { s.mu.Lock(); s.stopping = true; s.mu.Unlock() }
func (s *Service) Drain(ctx context.Context) error {
	s.Quiesce()
	s.shutdown()
	done := make(chan struct{})
	go func() { s.workers.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func object(value interface{}) (map[string]interface{}, error) {
	var raw []byte
	var err error
	switch v := value.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		raw, err = json.Marshal(value)
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > 4<<20 {
		return nil, errors.New("media JSON exceeds byte limit")
	}
	var result map[string]interface{}
	err = json.Unmarshal(raw, &result)
	return result, err
}
func ref(value interface{}) (daptinid.DaptinReferenceId, error) {
	text, ok := value.(string)
	id, err := uuid.Parse(text)
	if !ok || len(text) != 36 || err != nil || id == uuid.Nil {
		return daptinid.NullReferenceId, api2go.NewHTTPError(nil, "invalid media reference", 400)
	}
	return daptinid.DaptinReferenceId(id), nil
}
func receipt(row map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{"reference_id": daptinid.InterfaceToDIR(row["reference_id"]).String(), "state": row["state"], "operation": row["operation"]}
	if row["error"] != nil {
		out["error"] = row["error"]
	}
	if row["result"] != nil {
		if result, err := object(row["result"]); err == nil {
			out["result"] = result
		}
	}
	return out
}
func modelNames(settings map[string]interface{}) []string {
	names := []string{}
	for _, field := range []string{"vision_model", "decision_model", "transcription_model"} {
		if name, ok := settings[field].(string); ok && name != "" {
			names = append(names, name)
		}
	}
	return names
}

func (s *Service) admit(ctx context.Context, active *auth.SessionUser, table, operation string, source daptinid.DaptinReferenceId, requestID string, tx *sqlx.Tx) (map[string]interface{}, error) {
	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		return nil, api2go.NewHTTPError(nil, "media is draining", 503)
	}
	if (table == "rtc_session" || table == "rtc_stream") && s.rtc == nil {
		return nil, api2go.NewHTTPError(nil, "RTC media is not enabled", 503)
	}
	settings, err := s.config.binding(operation)
	if err != nil {
		return nil, api2go.NewHTTPError(err, "media operation is not configured", 503)
	}
	user, err := s.store.User(active, tx)
	if err != nil {
		return nil, err
	}
	sourceRow, err := s.store.Source(table, source, user, tx)
	if err != nil {
		return nil, err
	}
	if table == "rtc_stream" || table == "rtc_session" {
		if err = s.rtc().AuthorizeMediaAction(table, source, user, tx); err != nil {
			return nil, err
		}
	}
	if table == "rtc_stream" {
		settings["stream_session"], settings["stream_track"], settings["stream_kind"] = sourceRow["rtc_session_id"], sourceRow["track_id"], sourceRow["kind"]
		if operation == "captions" && sourceRow["kind"] != "audio" {
			return nil, api2go.NewHTTPError(nil, "captions require an audio publication", 400)
		}
	}
	for _, name := range modelNames(settings) {
		if err = s.store.Model(name, user, tx); err != nil {
			return nil, err
		}
	}
	version, err := resource.ResourceRowInt64(sourceRow["version"])
	if err != nil {
		return nil, err
	}
	if operation == "record" {
		if table != "rtc_session" {
			return nil, api2go.NewHTTPError(nil, "recording requires an RTC session", 400)
		}
		if err = s.store.RecordingStorage(); err != nil {
			return nil, err
		}
		sources, err := s.store.RecordingSources(source, user, tx)
		if err != nil {
			return nil, err
		}
		row, err := s.store.Create(ctx, user, table, source, version, operation, requestID, settings, tx)
		if err != nil {
			return nil, err
		}
		return s.store.AdmitRecording(ctx, user, row, sources, int64(s.config.RecordingSeconds), tx)
	}
	return s.store.Create(ctx, user, table, source, version, operation, requestID, settings, tx)
}

// check refreshes persisted identity, job access, source access and model grants
// before every external side effect. Invocation privilege does not enter here.
func (s *Service) check(ctx context.Context, id daptinid.DaptinReferenceId, active *auth.SessionUser) (map[string]interface{}, *auth.SessionUser, map[string]interface{}, error) {
	tx, err := s.store.Begin(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()
	user, err := s.store.User(active, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	row, err := s.store.Read("media_job", id, user, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	if daptinid.InterfaceToDIR(row["user_account_id"]) != user.UserReferenceId {
		return nil, nil, nil, api2go.NewHTTPError(nil, "media execution requires admitted owner", 403)
	}
	version, err := resource.ResourceRowInt64(row["auth_version"])
	if err != nil {
		return nil, nil, nil, err
	}
	if version != user.AuthVersion {
		return nil, nil, nil, api2go.NewHTTPError(nil, "media authentication revoked", 403)
	}
	settings, err := object(row["config"])
	if err != nil {
		return nil, nil, nil, err
	}
	if resource.StringOrEmpty(row["state"]) != "pending" {
		return row, user, settings, nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, fmt.Sprint(row["deadline_at"]))
	if instant, ok := row["deadline_at"].(time.Time); ok {
		deadline = instant
		err = nil
	}
	if err != nil || !time.Now().Before(deadline) {
		return nil, nil, nil, errors.New("media job expired")
	}
	table, source, err := mediaSource(row)
	if err != nil {
		return nil, nil, nil, err
	}
	sourceRow, err := s.store.Source(table, source, user, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	if table == "rtc_stream" && (daptinid.InterfaceToDIR(sourceRow["rtc_session_id"]) != daptinid.InterfaceToDIR(settings["stream_session"]) || sourceRow["track_id"] != settings["stream_track"] || sourceRow["kind"] != settings["stream_kind"]) {
		return nil, nil, nil, errors.New("media stream binding changed")
	}
	if table == "document" {
		version, err := resource.ResourceRowInt64(sourceRow["version"])
		if err != nil {
			return nil, nil, nil, err
		}
		expected, err := resource.ResourceRowInt64(row["source_version"])
		if err != nil || version != expected {
			return nil, nil, nil, errors.New("media source version changed")
		}
	}
	for _, name := range modelNames(settings) {
		if err = s.store.Model(name, user, tx); err != nil {
			return nil, nil, nil, err
		}
	}
	if row["operation"] == "record" {
		if err = s.store.CheckRecording(row, user, tx); err != nil {
			return nil, nil, nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	if table == "rtc_session" {
		if _, err = s.rtcAccess(ctx, source, user); err != nil {
			return nil, nil, nil, err
		}
	}
	if table == "rtc_stream" {
		if _, err = s.rtc().AuthorizeStream(ctx, source.String(), user); err != nil {
			return nil, nil, nil, err
		}
	}
	return row, user, settings, nil
}
func (s *Service) pending(ctx context.Context, id daptinid.DaptinReferenceId, user *auth.SessionUser) (map[string]interface{}, *auth.SessionUser, map[string]interface{}, error) {
	row, actor, settings, err := s.check(ctx, id, user)
	if err == nil && resource.StringOrEmpty(row["state"]) != "pending" {
		err = errors.New("media job is no longer pending")
	}
	return row, actor, settings, err
}
func (s *Service) rtcAccess(ctx context.Context, source daptinid.DaptinReferenceId, user *auth.SessionUser) (resource.RTCSession, error) {
	if s.rtc == nil {
		return resource.RTCSession{}, errors.New("RTC media is not enabled")
	}
	return s.rtc().AuthorizeMedia(ctx, source.String(), user)
}

func (s *Service) execute(ctx context.Context, id daptinid.DaptinReferenceId, user *auth.SessionUser, row, settings map[string]interface{}) (map[string]interface{}, error) {
	operation := resource.StringOrEmpty(row["operation"])
	if operation == "record" {
		return s.record(ctx, id, user, row, settings)
	}
	result := map[string]interface{}{"source_version": row["source_version"]}
	var captured rtc.Capture
	if source := daptinid.InterfaceToDIR(row["rtc_stream_id"]); source != daptinid.NullReferenceId {
		var err error
		if operation == "transcribe" || operation == "captions" {
			captured, err = s.rtc().AudioStream(ctx, source.String(), user, 5*time.Second)
		} else {
			captured, err = s.rtc().SnapshotStream(ctx, source.String(), user)
		}
		if err != nil {
			if operation == "captions" {
				return map[string]interface{}{"gap": boundedError(err), "ended_at": time.Now().UTC().Format(time.RFC3339Nano)}, nil
			}
			return nil, err
		}
		result["evidence"] = map[string]interface{}{"rtc_stream_id": source.String(), "rtc_session_id": settings["stream_session"], "track_id": settings["stream_track"], "observed_at": captured.ObservedAt.Format(time.RFC3339Nano), "ended_at": captured.EndedAt.Format(time.RFC3339Nano), "rtp_start": captured.FirstTimestamp, "rtp_end": captured.LastTimestamp, "ssrc": captured.SSRC, "clock": "server_observation"}
	} else if source := daptinid.InterfaceToDIR(row["rtc_session_id"]); source != daptinid.NullReferenceId {
		var err error
		if operation == "transcribe" {
			captured, err = s.rtc().Audio(ctx, source.String(), user, 5*time.Second)
		} else {
			captured, err = s.rtc().Snapshot(ctx, source.String(), user)
		}
		if err != nil {
			return nil, err
		}
		result["evidence"] = map[string]interface{}{"rtc_session_id": source.String(), "observed_at": captured.ObservedAt.Format(time.RFC3339Nano), "rtp_start": captured.FirstTimestamp, "rtp_end": captured.LastTimestamp, "ssrc": captured.SSRC, "clock": "server_observation"}
	} else {
		version, err := resource.ResourceRowInt64(row["source_version"])
		if err != nil {
			return nil, err
		}
		source := daptinid.InterfaceToDIR(row["document_id"])
		data, err := s.store.DocumentBytes(ctx, source, user, version, 16<<20)
		if err != nil {
			return nil, err
		}
		captured = rtc.Capture{Data: data}
		result["evidence"] = map[string]interface{}{"document_id": source.String(), "source_version": version}
	}
	if _, _, _, err := s.pending(ctx, id, user); err != nil {
		return nil, err
	}
	if operation == "transcribe" || operation == "captions" {
		audio, err := extractAudio(ctx, s.config.FFmpeg, captured.Data)
		if err != nil {
			return nil, err
		}
		if _, _, _, err = s.pending(ctx, id, user); err != nil {
			return nil, err
		}
		name := resource.StringOrEmpty(settings["transcription_model"])
		requestID := "media/" + id.String() + "/transcribe"
		if operation == "captions" {
			requestID = fmt.Sprintf("media/%s/caption/%v", id.String(), row["caption_sequence"])
		}
		response, err := s.gateway.Invoke(ctx, user, contract.Request{ID: contract.ID(requestID), PublicModel: name, Operation: contract.OperationTranscription, Transcription: &contract.AudioTranscriptionRequest{File: contract.MediaFile{Name: "audio.wav", ContentType: "audio/wav", Data: audio}, ResponseFormat: "json"}})
		if err != nil {
			return nil, err
		}
		if response.Transcription == nil {
			return nil, errors.New("gateway returned no transcription")
		}
		result["text"] = response.Transcription.Text
		result["model"] = response.Model
		result["usage"] = response.Usage.AllMeasures()
		result["final"] = true
		if len(response.Transcription.JSON) != 0 {
			var provider interface{}
			if json.Unmarshal(response.Transcription.JSON, &provider) == nil {
				result["provider_transcript"] = provider
			}
		}
		if captured.Name != "" && operation != "captions" {
			result["file"] = attachment(captured)
		}
		return result, nil
	}
	result["file"] = attachment(captured)
	if operation == "snapshot" {
		return result, nil
	}
	payload, _ := json.Marshal(map[string]interface{}{"model": settings["vision_model"], "messages": []interface{}{map[string]interface{}{"role": "user", "content": []interface{}{map[string]interface{}{"type": "text", "text": settings["prompt"]}, map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(captured.Data)}}}}}, "max_tokens": 512})
	request, err := openai.DecodeChatRequest(contract.ID("media/"+id.String()+"/vision"), payload)
	if err != nil {
		return nil, err
	}
	observation, err := s.gateway.Invoke(ctx, user, request)
	if err != nil {
		return nil, err
	}
	if observation.Chat == nil || len(observation.Chat.Choices) != 1 {
		return nil, errors.New("gateway returned no media observation")
	}
	text := ""
	for _, part := range observation.Chat.Choices[0].Message.Content {
		if part.Type == "text" || part.Type == "output_text" {
			text += part.Text
		}
	}
	result["observation"] = text
	result["vision_model"] = observation.Model
	result["vision_usage"] = observation.Usage.AllMeasures()
	if _, _, _, err = s.pending(ctx, id, user); err != nil {
		return nil, err
	}
	payload, _ = json.Marshal(map[string]interface{}{"model": settings["decision_model"], "state": map[string]interface{}{"observation": text, "evidence": result["evidence"]}, "questions": settings["questions"]})
	request, err = openai.DecodeDecisionRequest(contract.ID("media/"+id.String()+"/decision"), payload)
	if err != nil {
		return nil, err
	}
	decision, err := s.gateway.Invoke(ctx, user, request)
	if err != nil {
		return result, err
	}
	if decision.Decision == nil {
		return result, errors.New("gateway returned no decision")
	}
	result["answers"] = decision.Decision.Answers
	result["decision_model"] = decision.Model
	result["decision_usage"] = decision.Usage.AllMeasures()
	return result, nil
}
func attachment(capture rtc.Capture) []interface{} {
	return []interface{}{map[string]interface{}{"name": capture.Name, "type": capture.ContentType, "size": len(capture.Data), "file": "data:" + capture.ContentType + ";base64," + base64.StdEncoding.EncodeToString(capture.Data)}}
}

// Track the full delivery, including routing, waiting for Olric and unlocking.
// Only the executor holds an active slot and accepts job-specific cancellation.
func (s *Service) beginProcess(cancel context.CancelFunc) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return nil, errors.New("media processing capacity unavailable")
	}
	s.workers.Add(1)
	stop := context.AfterFunc(s.lifetime, cancel)
	return func() {
		stop()
		s.workers.Done()
	}, nil
}

func (s *Service) process(ctx context.Context, id daptinid.DaptinReferenceId, active *auth.SessionUser) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	done, err := s.beginProcess(cancel)
	if err != nil {
		return nil, err
	}
	defer done()
	// Remote delivery enters the same normal process action on the room owner,
	// before acquiring the shared media-job lock, so it cannot deadlock itself.
	current, actor, _, checkErr := s.check(ctx, id, active)
	if checkErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return s.fail(ctx, id, active)
	}
	if current["state"] != "pending" {
		return current, nil
	}
	table, source, sourceErr := mediaSource(current)
	if sourceErr != nil {
		return nil, sourceErr
	}
	if s.rtc != nil {
		forwarded, err := s.rtc().ForwardMedia(ctx, actor, table, source.String(), id.String())
		if err != nil {
			return nil, err
		}
		if forwarded {
			tx, err := s.store.Begin(ctx)
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
			return s.store.Read("media_job", id, actor, tx)
		}
	}
	// Serialize repeated action/worker delivery before claiming local capacity.
	// After the existing executor releases the lock, recheck the durable row;
	// do not acknowledge a pending job merely because another call is active.
	lock, err := s.locks.LockWithTimeout(ctx, id.String(), 40*time.Second, 40*time.Second)
	if err != nil {
		return nil, err
	}
	claimed := false
	defer func() {
		release, end := context.WithTimeout(context.Background(), time.Second)
		defer end()
		_ = lock.Unlock(release)
		if claimed {
			s.mu.Lock()
			delete(s.active, id.String())
			s.mu.Unlock()
		}
	}()
	row, user, settings, err := s.check(ctx, id, active)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return s.fail(ctx, id, active)
	}
	if resource.StringOrEmpty(row["state"]) != "pending" {
		return row, nil
	}
	s.mu.Lock()
	if s.stopping || len(s.active) >= 4 {
		s.mu.Unlock()
		return nil, errors.New("media processing capacity unavailable")
	}
	if s.active[id.String()] != nil {
		s.mu.Unlock()
		return nil, errors.New("media job is already running")
	}
	s.active[id.String()] = cancel
	claimed = true
	s.mu.Unlock()
	if resource.StringOrEmpty(row["operation"]) == "captions" {
		row, err = s.startCaption(ctx, user, row)
		if err != nil {
			return nil, err
		}
	}
	result, workErr := s.execute(ctx, id, user, row, settings)
	// A cancelled/denied job must not publish evidence gathered before revocation.
	finalCtx, end := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer end()
	current, currentUser, _, checkErr := s.check(finalCtx, id, user)
	if checkErr != nil {
		return s.fail(finalCtx, id, user)
	}
	if resource.StringOrEmpty(current["state"]) != "pending" {
		return current, nil
	}
	attrs := map[string]interface{}{"state": "completed", "result": result}
	if current["operation"] == "record" && result != nil {
		attrs["record_seconds"], attrs["record_bytes"] = result["record_seconds"], result["record_bytes"]
		if workErr == nil {
			attrs["artifact"] = result["artifact"]
		}
		delete(result, "artifact")
	}
	if encoded, err := json.Marshal(result); err != nil || len(encoded) > 4<<20 {
		workErr = errors.New("media result exceeds byte limit")
	}
	if workErr != nil {
		attrs["state"] = "failed"
		attrs["error"] = "media processing failed: " + boundedError(workErr)
		attrs["result"] = nil
	}
	if resource.StringOrEmpty(current["operation"]) == "captions" {
		attrs = finishCaption(current, result, workErr)
	}
	if resource.StringOrEmpty(current["operation"]) == "captions" {
		if encoded, err := json.Marshal(attrs["result"]); err != nil || len(encoded) > (3<<20)-(32<<10) {
			attrs = map[string]interface{}{"state": "completed", "result": endCaptions(current, "caption result byte limit reached"), "caption_ready": false}
		}
	}
	if ctx.Err() != nil {
		attrs = map[string]interface{}{"state": "failed", "error": "media processing deadline exceeded"}
		if resource.StringOrEmpty(current["operation"]) == "captions" {
			attrs["result"] = endCaptions(current, "processing deadline exceeded")
			attrs["caption_ready"] = false
		}
	}
	ctxWrite := database.WithCommitCallbacks(finalCtx)
	tx, err := s.store.Begin(ctxWrite)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if current["operation"] == "record" {
		if err = s.store.LockJob(id, tx); err != nil {
			return nil, err
		}
		current, err = s.store.Read("media_job", id, currentUser, tx)
		if err != nil {
			return nil, err
		}
		if current["state"] != "pending" {
			return current, nil
		}
		if err = s.store.CheckRecording(current, currentUser, tx); err != nil {
			_ = tx.Rollback()
			return s.fail(finalCtx, id, currentUser)
		}
	}
	updated, err := s.store.Update(ctxWrite, currentUser, current, attrs, tx)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// Failure settlement writes only terminal metadata under the admitted owner.
// It does not re-grant source/model access or publish evidence after revocation.
func (s *Service) fail(ctx context.Context, id daptinid.DaptinReferenceId, active *auth.SessionUser) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.store.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if active == nil {
		return nil, errors.New("media owner unavailable")
	}
	user, err := s.store.User(&auth.SessionUser{UserReferenceId: active.UserReferenceId}, tx)
	if err != nil {
		return nil, err
	}
	if err = s.store.LockJob(id, tx); err != nil {
		return nil, err
	}
	row, err := s.store.Read("media_job", id, user, tx)
	if err != nil {
		return nil, err
	}
	if daptinid.InterfaceToDIR(row["user_account_id"]) != user.UserReferenceId {
		return nil, errors.New("media settlement owner mismatch")
	}
	if resource.StringOrEmpty(row["state"]) != "pending" {
		return row, nil
	}
	attrs := map[string]interface{}{"state": "failed", "error": "media authorization, source version, or deadline is no longer valid", "result": nil}
	if resource.StringOrEmpty(row["operation"]) == "captions" {
		attrs["result"] = endCaptions(row, "authorization, source or deadline ended")
		attrs["caption_ready"] = false
	}
	row, err = s.store.Update(ctx, user, row, attrs, tx)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return row, nil
}
func boundedError(err error) string {
	text := err.Error()
	if len(text) > 150 {
		text = text[:150]
	}
	return text
}

type action struct {
	s                *Service
	table, operation string
}

func NewAction(s *Service, table, operation string) actionresponse.ActionPerformerInterface {
	return &action{s, table, operation}
}
func (a *action) Name() string {
	if a.table == "media_job" {
		return "media." + a.operation
	}
	return "media." + a.table + "." + a.operation
}
func (a *action) DoAction(_ actionresponse.Outcome, fields map[string]interface{}, tx *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	subject, _ := fields["subject"].(map[string]interface{})
	id, err := ref(subject["reference_id"])
	if err != nil {
		return nil, nil, []error{err}
	}
	user, _ := fields["sessionUser"].(*auth.SessionUser)
	request, _ := fields["httpRequest"].(*http.Request)
	if request == nil {
		return nil, nil, []error{errors.New("media requires server action context")}
	}
	ctx := request.Context()
	var row map[string]interface{}
	switch a.operation {
	case "process":
		if err = tx.Commit(); err == nil {
			row, err = a.s.process(ctx, id, user)
		}
		if err == nil {
			var continuation *sqlx.Tx
			continuation, err = a.s.store.Begin(ctx)
			if err == nil {
				*tx = *continuation
			}
		}
	case "cancel", "stop":
		user, err = a.s.store.User(user, tx)
		if err != nil {
			break
		}
		if err = a.s.store.LockJob(id, tx); err != nil {
			break
		}
		row, err = a.s.store.Read("media_job", id, user, tx)
		if err != nil {
			break
		}
		grant := a.s.store.Cruds["media_job"].GetObjectPermissionByReferenceId("media_job", id, tx)
		tableGrant := a.s.store.Cruds["media_job"].GetTablePermission("media_job", tx)
		if !tableGrant.CanExecute(user.UserReferenceId, user.Groups, a.s.store.Cruds["media_job"].AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, a.s.store.Cruds["media_job"].AdministratorGroupId) {
			err = api2go.NewHTTPError(nil, "media cancel denied", 403)
			break
		}
		if a.operation == "stop" {
			if row["operation"] != "record" {
				err = api2go.NewHTTPError(nil, "stop requires a recording job", 400)
				break
			}
			if row["state"] == "pending" {
				row, err = a.s.store.Update(ctx, user, row, map[string]interface{}{"stop_requested": true}, tx)
			}
			break
		}
		if resource.StringOrEmpty(row["state"]) == "pending" {
			attrs := map[string]interface{}{"state": "cancelled"}
			if resource.StringOrEmpty(row["operation"]) == "captions" {
				attrs["result"] = endCaptions(row, "cancelled")
				attrs["caption_ready"] = false
			}
			row, err = a.s.store.Update(ctx, user, row, attrs, tx)
			if err == nil {
				database.OnCommit(ctx, func() {
					a.s.mu.Lock()
					cancel := a.s.active[id.String()]
					a.s.mu.Unlock()
					if cancel != nil {
						cancel()
					}
				})
			}
		}
	default:
		requestID, _ := fields["request_id"].(string)
		row, err = a.s.admit(ctx, user, a.table, a.operation, id, requestID, tx)
	}
	if err != nil {
		return nil, nil, []error{err}
	}
	result := receipt(row)
	return api2go.Response{Res: api2go.NewApi2GoModelWithData("$media.response", nil, 0, nil, result)}, []actionresponse.ActionResponse{resource.NewActionResponse("media.job", result)}, nil
}
