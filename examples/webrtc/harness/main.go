// A bounded, deterministic DataChannel workflow driver. No agent runtime required.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/daptin/daptin/server/rtc"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

type client struct {
	ctx         context.Context
	base, token string
	http        *http.Client
	messages    chan webrtc.DataChannelMessage
	dc          *webrtc.DataChannel
}

func (c *client) action(table, name, subject string, attrs map[string]interface{}) (interface{}, error) {
	attrs[table+"_id"] = subject
	raw, _ := json.Marshal(map[string]interface{}{"attributes": attrs})
	req, err := http.NewRequestWithContext(c.ctx, "POST", c.base+"/action/"+table+"/"+name, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return nil, fmt.Errorf("action %s.%s: HTTP %d", table, name, response.StatusCode)
	}
	var result interface{}
	err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result)
	return result, err
}
func reference(value interface{}) string {
	switch v := value.(type) {
	case map[string]interface{}:
		if ref, ok := v["reference_id"].(string); ok {
			return ref
		}
		for _, child := range v {
			if ref := reference(child); ref != "" {
				return ref
			}
		}
	case []interface{}:
		for _, child := range v {
			if ref := reference(child); ref != "" {
				return ref
			}
		}
	}
	return ""
}
func (c *client) send(value interface{}) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(raw) > 20<<10 {
		return errors.New("message exceeds 20 KiB")
	}
	return c.dc.SendText(string(raw))
}
func (c *client) next() (webrtc.DataChannelMessage, error) {
	select {
	case value := <-c.messages:
		return value, nil
	case <-c.ctx.Done():
		return webrtc.DataChannelMessage{}, c.ctx.Err()
	}
}
func (c *client) control(kind string) (map[string]interface{}, error) {
	m, err := c.next()
	if err != nil {
		return nil, err
	}
	var value map[string]interface{}
	if !m.IsString {
		return nil, errors.New("unexpected binary control response")
	}
	if err = json.Unmarshal(m.Data, &value); err != nil {
		return nil, err
	}
	if value["type"] != kind {
		return nil, fmt.Errorf("expected %s, received %s", kind, m.Data)
	}
	return value, nil
}
func run() error {
	base := flag.String("url", os.Getenv("DAPTIN_URL"), "Daptin URL")
	room := flag.String("room", "", "room reference ID")
	channel := flag.String("channel", "", "backend rtc_chan reference ID")
	mode := flag.String("mode", "message", "message, action, send-file, receive-file")
	attrs := flag.String("attributes", "{}", "JSON message data or declared action inputs")
	filePath := flag.String("file", "", "local file to send, at most 4 MiB")
	ordered := flag.Bool("ordered", true, "must match backend channel")
	retransmits := flag.Int("max-retransmits", -1, "backend value; -1 means fully reliable")
	lifetime := flag.Int("max-lifetime-ms", -1, "backend value; -1 means unset")
	timeout := flag.Duration("timeout", 30*time.Second, "workflow deadline, at most 60s")
	flag.Parse()
	if *base == "" || os.Getenv("DAPTIN_TOKEN") == "" || *room == "" || *channel == "" {
		return errors.New("url, DAPTIN_TOKEN, room and channel are required")
	}
	if *timeout <= 0 || *timeout > time.Minute || *retransmits < -1 || *retransmits > 65535 || *lifetime < -1 || *lifetime > 65535 {
		return errors.New("invalid deadline or reliability limit")
	}
	if *retransmits >= 0 && *lifetime >= 0 {
		return errors.New("choose one reliability limit")
	}
	if *mode != "message" && *mode != "action" && *mode != "send-file" && *mode != "receive-file" {
		return errors.New("unsupported mode")
	}
	var inputs map[string]interface{}
	if err := json.Unmarshal([]byte(*attrs), &inputs); err != nil || inputs == nil {
		return errors.New("attributes must be a JSON object")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	c := &client{ctx: ctx, base: strings.TrimRight(*base, "/"), token: os.Getenv("DAPTIN_TOKEN"), http: &http.Client{Timeout: 10 * time.Second}, messages: make(chan webrtc.DataChannelMessage, 32)}
	result, err := c.action("rtc_room", "join", *room, map[string]interface{}{"request_id": uuid.NewString()})
	if err != nil {
		return err
	}
	session := reference(result)
	if session == "" {
		return errors.New("missing session receipt")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c.ctx = cleanup
		_, _ = c.action("rtc_session", "close", session, map[string]interface{}{})
	}()
	if _, err = c.action("rtc_session", "bind", session, map[string]interface{}{"channel_id": *channel}); err != nil {
		return err
	}
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return err
	}
	defer pc.Close()
	init := &webrtc.DataChannelInit{Ordered: ordered}
	if *retransmits >= 0 {
		v := uint16(*retransmits)
		init.MaxRetransmits = &v
	}
	if *lifetime >= 0 {
		v := uint16(*lifetime)
		init.MaxPacketLifeTime = &v
	}
	dc, err := pc.CreateDataChannel("rtc/"+*channel, init)
	if err != nil {
		return err
	}
	c.dc = dc
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		m.Data = bytes.Clone(m.Data)
		select {
		case c.messages <- m:
		default:
			cancel()
		}
	})
	signal, err := url.Parse(c.base)
	if err != nil {
		return err
	}
	if signal.Scheme == "https" {
		signal.Scheme = "wss"
	} else if signal.Scheme == "http" {
		signal.Scheme = "ws"
	} else {
		return errors.New("URL must use http or https")
	}
	signal.Path += "/rtc/sessions/" + session + "/signal"
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, signal.String(), http.Header{"Authorization": {"Bearer " + c.token}})
	if err != nil {
		return err
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(*timeout))
	_ = ws.SetWriteDeadline(time.Now().Add(*timeout))
	var ready rtc.Message
	if err = ws.ReadJSON(&ready); err != nil {
		return err
	}
	if err = pc.SetConfiguration(webrtc.Configuration{ICEServers: ready.ICEServers}); err != nil {
		return err
	}
	if ready.Type != "ready" {
		return errors.New("signaling unavailable")
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err = pc.SetLocalDescription(offer); err != nil {
		return err
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err = ws.WriteJSON(rtc.Message{Version: 1, Type: "offer", Revision: 1, SDP: pc.LocalDescription().SDP}); err != nil {
		return err
	}
	go func() {
		pending := []webrtc.ICECandidateInit{}
		for {
			var m rtc.Message
			if ws.ReadJSON(&m) != nil {
				cancel()
				return
			}
			switch m.Type {
			case "answer":
				if m.SDP == "" || pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: m.SDP}) != nil {
					cancel()
					return
				}
				for _, candidate := range pending {
					_ = pc.AddICECandidate(candidate)
				}
				pending = nil
			case "ice":
				if m.Candidate != nil {
					if pc.RemoteDescription() == nil {
						pending = append(pending, *m.Candidate)
					} else {
						_ = pc.AddICECandidate(*m.Candidate)
					}
				}
			case "error", "closed":
				cancel()
				return
			}
		}
	}()
	select {
	case <-opened:
	case <-ctx.Done():
		return ctx.Err()
	}
	if _, err = c.control("ready"); err != nil {
		return err
	}
	switch *mode {
	case "message", "action":
		frame := map[string]interface{}{"id": uuid.NewString(), "type": "message", "data": inputs}
		kind := "message"
		if *mode == "action" {
			frame = map[string]interface{}{"id": uuid.NewString(), "type": "action", "attributes": inputs}
			kind = "result"
		}
		if err = c.send(frame); err != nil {
			return err
		}
		v, err := c.control(kind)
		if err != nil {
			return err
		}
		if v["id"] != frame["id"] {
			return errors.New("response correlation mismatch")
		}
		if *mode == "message" && (v["sender_session"] != session || v["channel_id"] != *channel) {
			return errors.New("unexpected room sender or channel")
		}
		return json.NewEncoder(os.Stdout).Encode(v)
	case "send-file":
		f, err := os.Open(*filePath)
		if err != nil {
			return err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, 4<<20+1))
		if err != nil {
			return err
		}
		if len(data) > 4<<20 {
			return errors.New("file exceeds 4 MiB")
		}
		sum := sha256.Sum256(data)
		result, err := c.action("rtc_session", "send_file", session, map[string]interface{}{"channel_id": *channel, "request_id": uuid.NewString(), "name": filepath.Base(*filePath), "mime_type": "application/octet-stream", "size": len(data), "sha256": hex.EncodeToString(sum[:])})
		if err != nil {
			return err
		}
		ref := reference(result)
		if ref == "" {
			return errors.New("missing file receipt")
		}
		id, err := uuid.Parse(ref)
		if err != nil {
			return err
		}
		command := func(kind string) error {
			return c.send(map[string]interface{}{"id": uuid.NewString(), "type": kind, "transfer_id": ref})
		}
		if err = command("file.start"); err != nil {
			return err
		}
		ack, err := c.control("file.ack")
		if err != nil {
			return err
		}
		if ack["transfer_id"] != ref || ack["next"] != float64(0) || ack["received_bytes"] != float64(0) {
			return errors.New("unexpected initial acknowledgement")
		}
		for offset, seq := 0, 0; offset < len(data); seq++ {
			end := min(offset+16*1024, len(data))
			packet := make([]byte, 21+end-offset)
			packet[0] = 1
			copy(packet[1:17], id[:])
			binary.BigEndian.PutUint32(packet[17:21], uint32(seq))
			copy(packet[21:], data[offset:end])
			if err = dc.Send(packet); err != nil {
				return err
			}
			ack, err = c.control("file.ack")
			if err != nil {
				return err
			}
			if ack["transfer_id"] != ref || ack["next"] != float64(seq+1) || ack["received_bytes"] != float64(end) {
				return errors.New("unexpected chunk acknowledgement")
			}
			offset = end
		}
		if err = command("file.finish"); err != nil {
			return err
		}
		v, err := c.control("file.complete")
		if err != nil {
			return err
		}
		if v["transfer_id"] != ref || v["sha256"] != hex.EncodeToString(sum[:]) || v["size"] != float64(len(data)) {
			return errors.New("file completion receipt mismatch")
		}
		return json.NewEncoder(os.Stdout).Encode(v)
	case "receive-file":
		meta, err := c.control("file.start")
		if err != nil {
			return err
		}
		size, ok := meta["size"].(float64)
		if !ok || size < 0 || size > 4<<20 {
			return errors.New("invalid file size")
		}
		ref, _ := meta["transfer_id"].(string)
		id, err := uuid.Parse(ref)
		if err != nil {
			return err
		}
		received := []byte{}
		seq := uint32(0)
		for {
			m, err := c.next()
			if err != nil {
				return err
			}
			if m.IsString {
				var v map[string]interface{}
				if err = json.Unmarshal(m.Data, &v); err != nil {
					return err
				}
				if v["type"] != "file.complete" || v["transfer_id"] != ref || v["sha256"] != meta["sha256"] || v["size"] != size {
					return errors.New("transfer interrupted")
				}
				sum := sha256.Sum256(received)
				if float64(len(received)) != size || hex.EncodeToString(sum[:]) != meta["sha256"] {
					return errors.New("receiver checksum mismatch")
				}
				return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"type": "file.verified", "transfer_id": ref, "size": len(received), "sha256": hex.EncodeToString(sum[:])})
			}
			if len(m.Data) <= 21 || len(m.Data) > 21+16*1024 || m.Data[0] != 1 || !bytes.Equal(m.Data[1:17], id[:]) || binary.BigEndian.Uint32(m.Data[17:21]) != seq || float64(len(received)+len(m.Data)-21) > size {
				return errors.New("invalid incoming chunk")
			}
			received = append(received, m.Data[21:]...)
			seq++
		}
	}
	return nil
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
