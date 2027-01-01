package media

import (
	"context"
	"errors"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
)

func mediaSource(row map[string]interface{}) (string, daptinid.DaptinReferenceId, error) {
	table := ""
	ref := daptinid.NullReferenceId
	for _, name := range []string{"document", "rtc_session", "rtc_stream"} {
		id := daptinid.InterfaceToDIR(row[name+"_id"])
		if id != daptinid.NullReferenceId {
			if table != "" {
				return "", ref, errors.New("media job has multiple sources")
			}
			table, ref = name, id
		}
	}
	if table == "" {
		return "", ref, errors.New("media job has no source")
	}
	return table, ref, nil
}

func captionTimeline(row map[string]interface{}) map[string]interface{} {
	result, err := object(row["result"])
	if err != nil || result == nil {
		return map[string]interface{}{"segments": []interface{}{}, "revision": 0, "final": false}
	}
	if _, ok := result["segments"].([]interface{}); !ok {
		result["segments"] = []interface{}{}
	}
	return result
}

func (s *Service) startCaption(ctx context.Context, user *auth.SessionUser, row map[string]interface{}) (map[string]interface{}, error) {
	result := captionTimeline(row)
	segments := result["segments"].([]interface{})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if len(segments) > 0 {
		last := segments[len(segments)-1].(map[string]interface{})
		if last["final"] != true {
			last["state"], last["final"], last["revision"], last["gap"], last["ended_at"] = "gap", true, 1, "interrupted capture or inference", now
		}
	}
	segment := map[string]interface{}{"sequence": len(segments), "revision": 0, "state": "provisional", "final": false, "observed_at": now}
	if len(segments) > 0 {
		last := segments[len(segments)-1].(map[string]interface{})
		previous, _ := time.Parse(time.RFC3339Nano, resource.StringOrEmpty(last["ended_at"]))
		if !previous.IsZero() {
			segment["gap_before_ms"] = max(int64(0), time.Since(previous).Milliseconds())
		}
	}
	segments = append(segments, segment)
	result["segments"], result["revision"], result["final"] = segments, len(segments)*2-1, false
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.store.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	updated, err := s.store.Update(ctx, user, row, map[string]interface{}{"result": result, "caption_ready": false, "caption_sequence": len(segments) - 1}, tx)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

func finishCaption(row, result map[string]interface{}, workErr error) map[string]interface{} {
	timeline := captionTimeline(row)
	segments := timeline["segments"].([]interface{})
	if len(segments) == 0 {
		return map[string]interface{}{"state": "failed", "error": "caption progress unavailable"}
	}
	last := segments[len(segments)-1].(map[string]interface{})
	last["revision"], last["final"], last["state"], last["ended_at"] = 1, true, "final", time.Now().UTC().Format(time.RFC3339Nano)
	if workErr != nil {
		last["state"], last["gap"] = "gap", boundedError(workErr)
	} else {
		for key, value := range result {
			last[key] = value
		}
		if result["gap"] != nil {
			last["state"] = "gap"
		}
	}
	if evidence, ok := result["evidence"].(map[string]interface{}); ok {
		last["observed_at"], last["ended_at"] = evidence["observed_at"], evidence["ended_at"]
		if len(segments) > 1 {
			previous := segments[len(segments)-2].(map[string]interface{})
			start, err1 := time.Parse(time.RFC3339Nano, resource.StringOrEmpty(evidence["observed_at"]))
			end, err2 := time.Parse(time.RFC3339Nano, resource.StringOrEmpty(previous["ended_at"]))
			if err1 == nil && err2 == nil {
				last["gap_before_ms"] = max(int64(0), start.Sub(end).Milliseconds())
			}
		}

	}
	timeline["revision"] = len(segments) * 2
	timeline["final"] = false
	attrs := map[string]interface{}{"state": "pending", "result": timeline, "caption_ready": true}
	if workErr != nil {
		attrs["state"], attrs["error"], attrs["caption_ready"], timeline["final"] = "failed", "caption transcription failed: "+boundedError(workErr), false, true
	}
	if len(segments) >= 128 {
		attrs["state"], attrs["caption_ready"], timeline["final"], timeline["reason"] = "completed", false, true, "caption segment limit reached"
	}
	return attrs
}

func endCaptions(row map[string]interface{}, reason string) map[string]interface{} {
	result := captionTimeline(row)
	segments := result["segments"].([]interface{})
	if len(segments) > 0 {
		last := segments[len(segments)-1].(map[string]interface{})
		if last["final"] != true {
			last["state"], last["final"], last["revision"], last["gap"], last["ended_at"] = "gap", true, 1, reason, time.Now().UTC().Format(time.RFC3339Nano)
		}
	}
	result["final"], result["reason"], result["revision"] = true, reason, len(segments)*2
	return result
}
