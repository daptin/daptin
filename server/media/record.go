package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/rtc"
)

func recordFlag(value interface{}) (bool, error) { return strconv.ParseBool(fmt.Sprint(value)) }
func (s *Service) record(ctx context.Context, id daptinid.DaptinReferenceId, user *auth.SessionUser, row, settings map[string]interface{}) (map[string]interface{}, error) {
	seconds, ok := settings["record_seconds"].(float64)
	if !ok || seconds < 1 || seconds > 20 || float64(int64(seconds)) != seconds {
		return nil, errors.New("invalid frozen recording duration")
	}
	started, err := recordFlag(row["record_started"])
	if err != nil {
		return nil, err
	}
	if started {
		return nil, errors.New("interrupted recording cannot resume; use a fresh request_id")
	}
	stopped, err := recordFlag(row["stop_requested"])
	if err != nil {
		return nil, err
	}
	if stopped {
		return nil, errors.New("recording stopped before capture")
	}
	ctxWrite := database.WithCommitCallbacks(ctx)
	tx, err := s.store.Begin(ctxWrite)
	if err != nil {
		return nil, err
	}
	if err = s.store.LockJob(id, tx); err == nil {
		row, err = s.store.Read("media_job", id, user, tx)
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	stopped, err = recordFlag(row["stop_requested"])
	if err != nil || stopped || row["state"] != "pending" {
		_ = tx.Rollback()
		return nil, errors.New("recording stopped before capture")
	}
	row, err = s.store.Update(ctxWrite, user, row, map[string]interface{}{"record_started": true}, tx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	capture, workErr := s.rtc().Record(ctx, daptinid.InterfaceToDIR(row["audio_id"]).String(), daptinid.InterfaceToDIR(row["video_id"]).String(), user, time.Duration(seconds)*time.Second, func(check context.Context, duration time.Duration, bytes int64) (bool, error) {
		current, actor, _, err := s.pending(check, id, user)
		if err != nil {
			return false, err
		}
		stop, err := recordFlag(current["stop_requested"])
		if err != nil {
			return false, err
		}
		write := database.WithCommitCallbacks(check)
		tx, err := s.store.Begin(write)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		if err = s.store.LockJob(id, tx); err != nil {
			return false, err
		}
		current, err = s.store.Read("media_job", id, actor, tx)
		if err != nil {
			return false, err
		}
		if current["state"] != "pending" {
			return false, errors.New("recording ended")
		}
		stop, err = recordFlag(current["stop_requested"])
		if err != nil {
			return false, err
		}
		if _, err = s.store.Update(write, actor, current, map[string]interface{}{"record_seconds": int64((duration + time.Second - 1) / time.Second), "record_bytes": bytes}, tx); err != nil {
			return false, err
		}
		return stop, tx.Commit()
	})
	result := map[string]interface{}{"record_seconds": int64((capture.Duration + time.Second - 1) / time.Second), "record_bytes": capture.Bytes, "codecs": []string{"VP8", "Opus"}, "container": "webm"}
	if workErr != nil {
		return result, workErr
	}
	if _, _, _, err = s.pending(ctx, id, user); err != nil {
		return result, err
	}
	data, err := remuxRecording(ctx, s.config.FFmpeg, capture)
	if err != nil {
		return result, err
	}
	sum := sha256.Sum256(data)
	result["artifact"] = attachment(rtc.Capture{Data: data, Name: id.String() + ".webm", ContentType: "video/webm"})
	result["sha256"], result["size"] = hex.EncodeToString(sum[:]), len(data)
	result["audio_started_at"], result["video_started_at"] = capture.Audio.ObservedAt, capture.Video.ObservedAt
	result["audio_first_timestamp"], result["video_first_timestamp"] = capture.Audio.FirstTimestamp, capture.Video.FirstTimestamp
	result["audio_last_timestamp"], result["video_last_timestamp"] = capture.Audio.LastTimestamp, capture.Video.LastTimestamp
	result["timing"] = "independent RTP clocks; arrival offsets, not synchronized capture timestamps"
	return result, nil
}
