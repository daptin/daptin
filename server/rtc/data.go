package rtc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/pion/webrtc/v4"
)

const dataMessageLimit = 20 << 10

type dataFrame struct {
	ID         string                 `json:"id"`
	Type       string                 `json:"type"`
	Data       json.RawMessage        `json:"data,omitempty"`
	Attributes map[string]interface{} `json:"attributes,omitempty"`
	Transfer   string                 `json:"transfer_id,omitempty"`
}
type dataOutput struct {
	data []byte
	text bool
	done chan error
}
type dataChannel struct {
	p          *peer
	channel    *webrtc.DataChannel
	binding    resource.RTCDataBinding
	ctx        context.Context
	cancel     context.CancelFunc
	once       sync.Once
	in         chan webrtc.DataChannelMessage
	out        chan dataOutput
	low        chan struct{}
	validUntil time.Time   // p.mu
	file       *fileBuffer // owned by the input worker
}

func decodeDataFrame(data []byte) (dataFrame, error) {
	var frame dataFrame
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&frame); err != nil {
		return frame, err
	}
	if decoder.Decode(new(interface{})) != io.EOF || frame.ID == "" || len(frame.ID) > 80 {
		return frame, errors.New("invalid DataChannel envelope")
	}
	return frame, nil
}
func sameUint(a, b *uint16) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
func (p *peer) openData(channel *webrtc.DataChannel) {
	p.mu.Lock()
	reject := p.closing || p.channels >= 32 || len(p.data) >= 9
	if !reject {
		p.channels++
	}
	p.mu.Unlock()
	if reject {
		_ = channel.Close()
		return
	}
	label := channel.Label()
	var binding resource.RTCDataBinding
	if label == "echo" {
		binding = resource.RTCDataBinding{Reference: "echo", Kind: "echo", Ordered: true}
	} else {
		if !strings.HasPrefix(label, "rtc/") || len(label) != 40 {
			_ = channel.Close()
			return
		}
		ctx, cancel := context.WithTimeout(p.ctx, 2*time.Second)
		var err error
		binding, err = p.service.store.Channel(ctx, p.session.Reference, strings.TrimPrefix(label, "rtc/"), p.session.User)
		cancel()
		if err != nil {
			_ = channel.Close()
			return
		}
	}
	if channel.Protocol() != "" || channel.Ordered() != binding.Ordered || !sameUint(channel.MaxRetransmits(), binding.MaxRetransmits) || !sameUint(channel.MaxPacketLifeTime(), binding.MaxLifetime) {
		_ = channel.Close()
		return
	}
	ctx, cancel := context.WithCancel(p.ctx)
	d := &dataChannel{p: p, channel: channel, binding: binding, ctx: ctx, cancel: cancel, in: make(chan webrtc.DataChannelMessage, 16), out: make(chan dataOutput, 16), low: make(chan struct{}, 1), validUntil: time.Now().Add(3 * time.Second)}
	p.mu.Lock()
	if p.data == nil {
		p.data = map[string]*dataChannel{}
	}
	duplicate := p.data[binding.Reference] != nil || len(p.data) >= 9 || p.closing
	if !duplicate {
		p.data[binding.Reference] = d
	}
	p.mu.Unlock()
	if duplicate {
		cancel()
		_ = channel.Close()
		return
	}
	channel.SetBufferedAmountLowThreshold(64 << 10)
	channel.OnBufferedAmountLow(func() {
		select {
		case d.low <- struct{}{}:
		default:
		}
	})
	channel.OnClose(func() {
		d.cancel()
		p.mu.Lock()
		if p.data[binding.Reference] == d {
			delete(p.data, binding.Reference)
		}
		p.mu.Unlock()
	})
	channel.OnMessage(func(message webrtc.DataChannelMessage) {
		limit := dataMessageLimit
		if binding.Kind == "echo" {
			limit = 64 << 10
		}
		p.mu.Lock()
		if time.Since(p.dataWindow) >= time.Second {
			p.dataWindow = time.Now()
			p.dataMessages = 0
		}
		p.dataMessages++
		rate := p.dataMessages > 512
		p.mu.Unlock()
		if rate || len(message.Data) > limit || !d.allowed() {
			d.close()
			return
		}
		message.Data = bytes.Clone(message.Data)
		select {
		case d.in <- message:
		case <-ctx.Done():
		default:
			if !d.lossy() {
				d.close()
			}
		}
	})
	if binding.Kind != "echo" {
		channel.OnOpen(func() {
			_ = d.sendJSON(d.ctx, map[string]interface{}{"type": "ready", "channel_id": binding.Reference, "kind": binding.Kind}, false)
		})
	}
	p.worker(d.write)
	p.worker(d.read)
}
func (d *dataChannel) lossy() bool {
	return d.binding.MaxLifetime != nil || d.binding.MaxRetransmits != nil
}
func (d *dataChannel) allowed() bool {
	d.p.mu.Lock()
	defer d.p.mu.Unlock()
	return d.p.service.store.RoomLeaseValid(d.p.session.Room, d.p.session.Generation) && d.ctx.Err() == nil && time.Now().Before(d.validUntil) && time.Now().Before(d.p.validUntil)
}
func (d *dataChannel) close() {
	d.once.Do(func() {
		d.cancel()
		_ = d.channel.Close()
		d.p.mu.Lock()
		if d.p.data[d.binding.Reference] == d {
			delete(d.p.data, d.binding.Reference)
		}
		d.p.mu.Unlock()
	})
}
func (p *peer) syncData(ctx context.Context) error {
	until := time.Now().Add(3 * time.Second)
	bindings, err := p.service.store.Channels(ctx, p.session.Reference, p.session.User)
	if err != nil {
		return err
	}
	allowed := map[string]int64{"echo": 0}
	for _, b := range bindings {
		allowed[b.Reference] = b.Version
	}
	p.mu.Lock()
	closeChannels := []*dataChannel{}
	for id, d := range p.data {
		version, ok := allowed[id]
		if !ok || version != d.binding.Version {
			closeChannels = append(closeChannels, d)
		} else {
			d.validUntil = until
		}
	}
	p.mu.Unlock()
	for _, d := range closeChannels {
		d.close()
	}
	return nil
}
func (d *dataChannel) enqueue(ctx context.Context, data []byte, text, wait bool) error {
	if len(data) > 64<<10 || !d.allowed() {
		return errors.New("DataChannel unavailable")
	}
	message := dataOutput{data: bytes.Clone(data), text: text}
	if wait {
		message.done = make(chan error, 1)
	}
	select {
	case d.out <- message:
	case <-d.ctx.Done():
		return d.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	default:
		if !d.lossy() {
			d.close()
		}
		return errors.New("DataChannel send queue full")
	}
	if !wait {
		return nil
	}
	select {
	case err := <-message.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}
func (d *dataChannel) sendJSON(ctx context.Context, value interface{}, wait bool) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > 64<<10 {
		return errors.New("DataChannel response exceeds byte limit")
	}
	return d.enqueue(ctx, data, true, wait)
}
func (d *dataChannel) write() {
	defer d.close()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case message := <-d.out:
			for d.channel.BufferedAmount() > 256<<10 {
				if d.lossy() {
					break
				}
				select {
				case <-d.ctx.Done():
					return
				case <-d.low:
				case <-ticker.C:
				}
			}
			var err error
			if !d.allowed() || (d.lossy() && d.channel.BufferedAmount() > 256<<10) {
				err = errors.New("DataChannel grant or buffer unavailable")
			} else if !d.p.consume(len(message.data)) {
				err = errors.New("RTC byte limit reached")
			} else if message.text {
				err = d.channel.SendText(string(message.data))
			} else {
				err = d.channel.Send(message.data)
			}
			if message.done != nil {
				message.done <- err
			}
			if err != nil && !d.lossy() {
				return
			}
		}
	}
}
func (d *dataChannel) read() {
	defer d.close()
	defer d.clearFile()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			if d.file != nil {
				if !time.Now().Before(d.file.info.Deadline) {
					return
				}
				ctx, cancel := context.WithTimeout(d.ctx, time.Second)
				file, err := d.p.service.store.FileProgress(ctx, d.p.session.Reference, d.file.info.Reference, d.p.session.User, -1)
				cancel()
				if err != nil || file.State != "pending" {
					d.fileError(errors.New("transfer ended"))
					return
				}
			}
		case message := <-d.in:
			if !d.allowed() || !d.p.consume(len(message.Data)) {
				return
			}
			if d.binding.Kind == "echo" {
				if d.enqueue(d.ctx, message.Data, message.IsString, true) != nil {
					return
				}
				continue
			}
			ctx, cancel := context.WithTimeout(d.ctx, 30*time.Second)
			if !message.IsString && d.binding.Kind == "file" {
				err := d.chunk(ctx, message.Data)
				cancel()
				if err != nil {
					d.fileError(err)
					return
				}
				continue
			}
			if !message.IsString {
				cancel()
				return
			}
			frame, err := decodeDataFrame(message.Data)
			if err != nil {
				cancel()
				return
			}
			switch d.binding.Kind {
			case "room":
				if frame.Type != "message" || len(frame.Data) == 0 || frame.Attributes != nil || frame.Transfer != "" {
					err = errors.New("invalid room message")
				} else {
					d.broadcast(ctx, map[string]interface{}{"type": "message", "id": frame.ID, "sender_session": d.p.session.Reference, "channel_id": d.binding.Reference, "data": frame.Data}, nil, false)
				}
			case "action":
				if frame.Type != "action" || len(frame.Data) != 0 || frame.Transfer != "" {
					err = errors.New("invalid action message")
				} else {
					if err = d.p.authenticate(ctx); err == nil {
						var responses interface{}
						responses, err = d.p.service.store.ChannelAction(ctx, d.p.session.Reference, d.binding, d.p.session.User, frame.Attributes)
						if err == nil {
							err = d.revalidate(ctx)
							if err == nil {
								err = d.sendJSON(ctx, map[string]interface{}{"type": "result", "id": frame.ID, "responses": responses}, true)
							}
						}
					}
				}
			case "file":
				err = d.fileControl(ctx, frame)
			}
			if err != nil {
				_ = d.sendJSON(ctx, map[string]interface{}{"type": "error", "id": frame.ID, "error": "request denied or invalid"}, true)
			}
			cancel()
		}
	}
}
func (d *dataChannel) revalidate(ctx context.Context) error {
	if err := d.p.authenticate(ctx); err != nil {
		return err
	}
	binding, err := d.p.service.store.Channel(ctx, d.p.session.Reference, d.binding.Reference, d.p.session.User)
	if err != nil {
		return err
	}
	if binding.Version != d.binding.Version {
		return errors.New("RTC binding changed")
	}
	return nil
}
func (d *dataChannel) broadcast(ctx context.Context, value interface{}, binary []byte, wait bool) {
	d.p.service.mu.Lock()
	peers := []*peer{}
	for _, p := range d.p.service.peers {
		peers = append(peers, p)
	}
	d.p.service.mu.Unlock()
	for _, p := range peers {
		p.mu.Lock()
		target := p.data[d.binding.Reference]
		p.mu.Unlock()
		if (d.binding.Kind == "file" && target == d) || target == nil || target.binding.Version != d.binding.Version || !target.allowed() {
			continue
		}
		if binary != nil {
			_ = target.enqueue(ctx, binary, false, wait)
		} else {
			_ = target.sendJSON(ctx, value, wait)
		}
	}
}
