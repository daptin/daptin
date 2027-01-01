package rtc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/ivfwriter"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"
)

type Recording struct {
	Audio, Video Capture
	Bytes        int64
	Duration     time.Duration
}
type recordingBuffer struct{ bytes.Buffer }

func (b *recordingBuffer) Write(data []byte) (int, error) {
	if len(data) > resource.RecordingByteLimit-b.Len() {
		return 0, errors.New("recording container exceeds byte limit")
	}
	return b.Buffer.Write(data)
}

// Record consumes the existing bounded, authorized taps. Progress owns fresh
// job/source permissions and durable checkpoints; no database transaction spans
// capture. The two RTP clocks remain independent, with arrival offsets retained.
func (s *Service) Record(ctx context.Context, audioRef, videoRef string, user *auth.SessionUser, limit time.Duration, progress func(context.Context, time.Duration, int64) (bool, error)) (result Recording, err error) {
	if limit <= 0 || limit > 20*time.Second {
		return result, errors.New("recording must fit within twenty seconds")
	}
	audioPeer, audio, releaseAudio, err := s.tap(ctx, audioRef, user, webrtc.RTPCodecTypeAudio)
	if err != nil {
		return result, err
	}
	defer releaseAudio()
	videoPeer, video, releaseVideo, err := s.tap(ctx, videoRef, user, webrtc.RTPCodecTypeVideo)
	if err != nil {
		return result, err
	}
	defer releaseVideo()
	if audioPeer != videoPeer {
		return result, errors.New("recording tracks must have the same publisher")
	}
	var audioOut, videoOut recordingBuffer
	audioWriter, err := oggwriter.NewWith(&audioOut, 48000, 2)
	if err != nil {
		return result, err
	}
	var videoWriter *ivfwriter.IVFWriter
	defer func() {
		if audioWriter != nil {
			_ = audioWriter.Close()
		}
		if videoWriter != nil {
			_ = videoWriter.Close()
		}
	}()
	start := time.Now()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	defer func() { result.Duration = min(time.Since(start), limit) }()
	var audioSeq, videoSeq uint16
	audioCount, videoCount := 0, 0
	finish := func() error {
		if audioCount == 0 || videoCount == 0 || videoWriter == nil {
			return errors.New("recording needs complete audio and video samples")
		}
		if err := audioWriter.Close(); err != nil {
			return err
		}
		if err := videoWriter.Close(); err != nil {
			return err
		}
		audioWriter = nil
		videoWriter = nil
		result.Audio.Data = audioOut.Bytes()
		result.Video.Data = videoOut.Bytes()
		result.Audio.EndedAt = time.Now().UTC()
		result.Video.EndedAt = result.Audio.EndedAt
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-audioPeer.ctx.Done():
			return result, errors.New("recording publisher closed")
		case err := <-audio.failed:
			return result, err
		case err := <-video.failed:
			return result, err
		case <-timer.C:
			err = finish()
			return result, err
		case <-ticker.C:
			check, cancel := context.WithTimeout(ctx, 2*time.Second)
			stop, err := progress(check, min(time.Since(start), limit), result.Bytes)
			cancel()
			if err != nil {
				return result, err
			}
			if stop {
				err = finish()
				return result, err
			}
		case packet := <-audio.packets:
			if result.Bytes+int64(len(packet.Payload)) > resource.RecordingByteLimit {
				return result, errors.New("recording byte limit reached")
			}
			if audioCount > 0 && (packet.SequenceNumber != audioSeq+1 || packet.SSRC != result.Audio.SSRC) {
				return result, errors.New("recording audio gap or generation change")
			}
			if audioCount == 0 {
				result.Audio = Capture{Name: "audio.ogg", ContentType: "audio/ogg", ObservedAt: time.Now().UTC(), FirstTimestamp: packet.Timestamp, SSRC: packet.SSRC}
			}
			audioSeq = packet.SequenceNumber
			audioCount++
			result.Audio.LastTimestamp = packet.Timestamp
			result.Bytes += int64(len(packet.Payload))
			if err = audioWriter.WriteRTP(packet); err != nil {
				return result, err
			}
		case packet := <-video.packets:
			if result.Bytes+int64(len(packet.Payload)) > resource.RecordingByteLimit {
				return result, errors.New("recording byte limit reached")
			}
			result.Bytes += int64(len(packet.Payload))
			if videoWriter == nil {
				width, height, ok := recordingKeyframe(packet)
				if !ok {
					continue
				}
				videoWriter, err = ivfwriter.NewWith(&videoOut, ivfwriter.WithWidthAndHeight(width, height), ivfwriter.WithFrameRate(1, 90000), ivfwriter.WithDirectPTS())
				if err != nil {
					return result, err
				}
				result.Video = Capture{Name: "video.ivf", ContentType: "video/x-ivf", ObservedAt: time.Now().UTC(), FirstTimestamp: packet.Timestamp, SSRC: packet.SSRC}
			} else if videoCount > 0 && (packet.SequenceNumber != videoSeq+1 || packet.SSRC != result.Video.SSRC) {
				return result, errors.New("recording video gap or generation change")
			}
			videoSeq = packet.SequenceNumber
			videoCount++
			result.Video.LastTimestamp = packet.Timestamp
			if err = videoWriter.WriteRTP(packet); err != nil {
				return result, err
			}
		}
	}
}
func recordingKeyframe(packet *rtp.Packet) (uint16, uint16, bool) {
	var frame codecs.VP8Packet
	if _, err := frame.Unmarshal(packet.Payload); err != nil || frame.S != 1 || len(frame.Payload) < 10 || frame.Payload[0]&1 != 0 {
		return 0, 0, false
	}
	data := frame.Payload
	if !bytes.Equal(data[3:6], []byte{0x9d, 0x01, 0x2a}) {
		return 0, 0, false
	}
	width, height := binary.LittleEndian.Uint16(data[6:8])&0x3fff, binary.LittleEndian.Uint16(data[8:10])&0x3fff
	return width, height, width > 0 && height > 0 && width <= 2560 && height <= 1440
}
