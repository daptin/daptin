package rtc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
)

const fileChunkSize = 16 << 10
const fileHeaderSize = 21

type fileBuffer struct {
	info    resource.RTCFile
	data    bytes.Buffer
	next    uint32
	last    [32]byte
	targets []*dataChannel
}

func (d *dataChannel) clearFile() {
	if d.file == nil {
		return
	}
	file := d.file
	for _, target := range file.targets {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = target.sendJSON(ctx, map[string]interface{}{"type": "file.cancelled", "transfer_id": file.info.Reference}, false)
		cancel()
	}
	file.data = bytes.Buffer{}
	d.file = nil
	d.p.service.fileSlots.Add(-1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = d.p.service.store.AbortFile(ctx, d.p.session.Reference, file.info.Reference, d.p.session.User)
}
func (d *dataChannel) fileError(_ error) {
	if d.file != nil {
		ctx, cancel := context.WithTimeout(d.ctx, time.Second)
		_ = d.sendJSON(ctx, map[string]interface{}{"type": "file.cancelled", "transfer_id": d.file.info.Reference}, false)
		cancel()
	}
}
func (d *dataChannel) fileControl(ctx context.Context, frame dataFrame) error {
	if frame.Transfer == "" || frame.Attributes != nil || len(frame.Data) != 0 {
		return errors.New("invalid file command")
	}
	if err := d.revalidate(ctx); err != nil {
		return err
	}
	switch frame.Type {
	case "file.start":
		if d.file != nil {
			return errors.New("file already active")
		}
		info, err := d.p.service.store.FileProgress(ctx, d.p.session.Reference, frame.Transfer, d.p.session.User, -1)
		if err != nil {
			return err
		}
		if info.Channel != d.binding.Reference {
			return errors.New("wrong file channel")
		}
		if info.State == "completed" {
			return d.sendJSON(ctx, map[string]interface{}{"type": "file.complete", "id": frame.ID, "transfer_id": info.Reference}, true)
		}
		if info.State != "pending" || info.Received != 0 {
			return errors.New("file is not restartable")
		}
		if d.p.service.fileSlots.Add(1) > 8 {
			d.p.service.fileSlots.Add(-1)
			return errors.New("file staging capacity reached")
		}
		var targets []*dataChannel
		if d.binding.Document == [16]byte{} {
			targets = d.receivers()
		}
		if d.binding.Document == [16]byte{} && len(targets) == 0 {
			_ = d.p.service.store.AbortFile(ctx, d.p.session.Reference, info.Reference, d.p.session.User)
			d.p.service.fileSlots.Add(-1)
			return errors.New("no receiving file participant")
		}
		d.file = &fileBuffer{info: info, targets: targets}
		d.file.data.Grow(int(info.Size))
		if d.binding.Document == [16]byte{} {
			if err := d.sendFile(ctx, map[string]interface{}{"type": "file.start", "transfer_id": info.Reference, "name": info.Name, "mime_type": info.MIME, "size": info.Size, "sha256": info.SHA256, "sender_session": d.p.session.Reference, "deadline_at": info.Deadline.Format(time.RFC3339Nano)}, nil); err != nil {
				d.clearFile()
				return err
			}
		}
		return d.sendJSON(ctx, map[string]interface{}{"type": "file.ack", "id": frame.ID, "transfer_id": info.Reference, "next": 0, "received_bytes": 0}, true)
	case "file.finish":
		if d.file == nil || d.file.info.Reference != frame.Transfer {
			return errors.New("no matching staged file")
		}
		ctx, cancel := context.WithDeadline(ctx, d.file.info.Deadline)
		defer cancel()
		info, err := d.p.service.store.CompleteFile(ctx, d.p.session.Reference, frame.Transfer, d.p.session.User, d.file.data.Bytes())
		if err != nil {
			d.fileError(err)
			d.clearFile()
			return err
		}
		targets := d.file.targets
		d.file = nil
		d.p.service.fileSlots.Add(-1)
		result := map[string]interface{}{"type": "file.complete", "id": frame.ID, "transfer_id": info.Reference, "sha256": info.SHA256, "size": info.Size}
		if d.binding.Document == [16]byte{} {
			for _, target := range targets {
				_ = target.sendJSON(ctx, result, true)
			}
		}
		return d.sendJSON(ctx, result, true)
	case "file.cancel":
		if d.file == nil || d.file.info.Reference != frame.Transfer {
			return errors.New("no matching staged file")
		}
		if err := d.p.service.store.CancelFile(ctx, d.p.session.Reference, frame.Transfer, d.p.session.User); err != nil {
			return err
		}
		d.clearFile()
		return d.sendJSON(ctx, map[string]interface{}{"type": "file.cancelled", "id": frame.ID, "transfer_id": frame.Transfer}, true)
	default:
		return errors.New("unsupported file command")
	}
}

func (d *dataChannel) chunk(ctx context.Context, data []byte) error {
	if len(data) <= fileHeaderSize || len(data) > fileHeaderSize+fileChunkSize || data[0] != 1 || d.file == nil {
		return errors.New("invalid file chunk")
	}
	var id uuid.UUID
	copy(id[:], data[1:17])
	if id.String() != d.file.info.Reference {
		return errors.New("file chunk belongs to another transfer")
	}
	index := binary.BigEndian.Uint32(data[17:21])
	payload := data[21:]
	sum := sha256.Sum256(payload)
	if index+1 == d.file.next && sum == d.file.last {
		return d.sendJSON(ctx, map[string]interface{}{"type": "file.ack", "transfer_id": id.String(), "next": d.file.next, "received_bytes": d.file.data.Len()}, true)
	}
	if index != d.file.next || int64(d.file.data.Len()+len(payload)) > d.file.info.Size || (len(payload) != fileChunkSize && int64(d.file.data.Len()+len(payload)) != d.file.info.Size) {
		return errors.New("file chunk sequence or size mismatch")
	}
	if _, err := d.p.service.store.FileProgress(ctx, d.p.session.Reference, id.String(), d.p.session.User, int64(d.file.data.Len()+len(payload))); err != nil {
		return err
	}
	d.file.data.Write(payload)
	d.file.next++
	d.file.last = sum
	if d.binding.Document == [16]byte{} {
		if err := d.sendFile(ctx, nil, data); err != nil {
			return err
		}
	}
	return d.sendJSON(ctx, map[string]interface{}{"type": "file.ack", "transfer_id": id.String(), "next": d.file.next, "received_bytes": d.file.data.Len()}, true)
}

func (d *dataChannel) receivers() []*dataChannel {
	d.p.service.mu.Lock()
	peers := []*peer{}
	for _, p := range d.p.service.peers {
		peers = append(peers, p)
	}
	d.p.service.mu.Unlock()
	result := []*dataChannel{}
	for _, p := range peers {
		p.mu.Lock()
		target := p.data[d.binding.Reference]
		p.mu.Unlock()
		if target != nil && target != d && target.channel.ReadyState() == webrtc.DataChannelStateOpen && target.binding.Version == d.binding.Version && target.allowed() {
			result = append(result, target)
		}
	}
	return result
}
func (d *dataChannel) sendFile(ctx context.Context, value interface{}, data []byte) error {
	live := []*dataChannel{}
	for _, target := range d.file.targets {
		var err error
		if data != nil {
			err = target.enqueue(ctx, data, false, true)
		} else {
			err = target.sendJSON(ctx, value, true)
		}
		if err == nil {
			live = append(live, target)
		}
	}
	d.file.targets = live
	if len(live) == 0 {
		return errors.New("file recipients disconnected")
	}
	return nil
}
