// Consented, bounded peer file/control harness. Daptin mediates signaling only.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/daptin/daptin/server/rtc"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

const limit = 4 << 20

type manifest struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	base := flag.String("url", os.Getenv("DAPTIN_URL"), "Daptin entry URL")
	session := flag.String("session", "", "admitted P2P session")
	peer := flag.String("peer", "", "mutually consented target session")
	input := flag.String("file", "", "file to send, up to 4 MiB")
	output := flag.String("out", "", "explicit local destination for a received file")
	timeout := flag.Duration("timeout", 45*time.Second, "workflow deadline (maximum 90 seconds)")
	flag.Parse()
	if *session == "" || *peer == "" || (*input == "") == (*output == "") || *timeout <= 0 || *timeout > 90*time.Second {
		return errors.New("provide session, peer, and exactly one of file/out; timeout <= 90s")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	var content []byte
	var outgoing manifest
	if *input != "" {
		info, e := os.Stat(*input)
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit {
			return errors.New("file exceeds harness limit")
		}
		content, e = os.ReadFile(*input)
		if e != nil {
			return e
		}
		if len(content) > limit {
			return errors.New("file changed beyond harness limit")
		}
		hash := sha256.Sum256(content)
		outgoing = manifest{Type: "file", Name: filepath.Base(*input), Size: len(content), SHA256: hex.EncodeToString(hash[:])}
	}
	u, err := url.Parse(*base)
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else if u.Scheme == "http" {
		u.Scheme = "ws"
	} else {
		return errors.New("HTTP(S) entry URL required")
	}
	u.Path = "/rtc/sessions/" + *session + "/signal"
	ws, response, err := websocket.DefaultDialer.DialContext(ctx, u.String(), http.Header{"Authorization": {"Bearer " + os.Getenv("DAPTIN_TOKEN")}})
	if err != nil {
		if response != nil {
			response.Body.Close()
		}
		return err
	}
	defer ws.Close()
	var writes sync.Mutex
	send := func(m rtc.Message) error {
		writes.Lock()
		defer writes.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(3 * time.Second))
		return ws.WriteJSON(m)
	}
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetSCTPMaxMessageSize(20 << 10)
	settings.SetSCTPMaxReceiveBufferSize(256 << 10)
	stop := context.AfterFunc(ctx, func() { _ = ws.Close() })
	defer stop()
	var ready rtc.Message
	if err = ws.ReadJSON(&ready); err != nil {
		return err
	}
	if ready.Type != "ready" || ready.Topology != "p2p" {
		return errors.New("session is not configured for direct peering")
	}
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{ICEServers: ready.ICEServers})
	if err != nil {
		return err
	}
	defer pc.Close()
	done := make(chan manifest, 1)
	fail := make(chan error, 1)
	var once sync.Once
	errorOut := func(e error) {
		select {
		case fail <- e:
		default:
		}
	}
	configure := func(dc *webrtc.DataChannel) {
		if dc.Label() != "file" || !dc.Ordered() {
			dc.Close()
			return
		}
		var expected manifest
		received := []byte{}
		dc.OnMessage(func(m webrtc.DataChannelMessage) {
			if m.IsString {
				var v manifest
				if json.Unmarshal(m.Data, &v) != nil {
					errorOut(errors.New("invalid peer envelope"))
					return
				}
				if v.Type == "received" && *input != "" {
					if v.SHA256 != outgoing.SHA256 || v.Size != outgoing.Size {
						errorOut(errors.New("peer acknowledgment mismatch"))
						return
					}
					once.Do(func() { done <- v })
					return
				}
				if v.Type != "file" || *output == "" || expected.Type != "" || v.Size < 1 || v.Size > limit || len(v.SHA256) != 64 {
					errorOut(errors.New("invalid file declaration"))
					return
				}
				expected = v
				return
			}
			if expected.Type != "file" || len(m.Data) > 16<<10 || len(received)+len(m.Data) > expected.Size {
				errorOut(errors.New("invalid peer file chunk"))
				return
			}
			received = append(received, m.Data...)
			if len(received) == expected.Size {
				hash := sha256.Sum256(received)
				if hex.EncodeToString(hash[:]) != expected.SHA256 {
					errorOut(errors.New("file hash mismatch"))
					return
				}
				if e := os.WriteFile(*output, received, 0600); e != nil {
					errorOut(e)
					return
				}
				expected.Type = "received"
				raw, _ := json.Marshal(expected)
				if e := dc.SendText(string(raw)); e != nil {
					errorOut(e)
					return
				}
				once.Do(func() { done <- expected })
			}
		})
		dc.OnOpen(func() {
			if *input == "" {
				return
			}
			go func() {
				raw, _ := json.Marshal(outgoing)
				if e := dc.SendText(string(raw)); e != nil {
					errorOut(e)
					return
				}
				for offset := 0; offset < len(content); {
					if ctx.Err() != nil {
						return
					}
					if dc.BufferedAmount() > 256<<10 {
						time.Sleep(5 * time.Millisecond)
						continue
					}
					end := min(offset+(16<<10), len(content))
					if e := dc.Send(content[offset:end]); e != nil {
						errorOut(e)
						return
					}
					offset = end
				}
			}()
		})
	}
	pc.OnDataChannel(configure)
	if *session < *peer {
		dc, e := pc.CreateDataChannel("file", nil)
		if e != nil {
			return e
		}
		configure(dc)
	}
	signalSDP := func(kind string, revision int) error {
		var desc webrtc.SessionDescription
		var e error
		if kind == "offer" {
			desc, e = pc.CreateOffer(nil)
		} else {
			desc, e = pc.CreateAnswer(nil)
		}
		if e != nil {
			return e
		}
		gathered := webrtc.GatheringCompletePromise(pc)
		if e = pc.SetLocalDescription(desc); e != nil {
			return e
		}
		select {
		case <-gathered:
		case <-ctx.Done():
			return ctx.Err()
		}
		return send(rtc.Message{Version: 1, Type: kind, Target: *peer, Revision: revision, SDP: pc.LocalDescription().SDP})
	}
	go func() {
		for {
			var m rtc.Message
			if e := ws.ReadJSON(&m); e != nil {
				errorOut(e)
				return
			}
			switch m.Type {
			case "peer_ready":
				if pc == nil || m.Target != *peer {
					errorOut(errors.New("unexpected peer readiness"))
					return
				}
				if *session < *peer {
					if e := signalSDP("offer", 1); e != nil {
						errorOut(e)
						return
					}
				}
			case "offer", "answer":
				if pc == nil || m.Target != *peer {
					errorOut(errors.New("unintended signaling sender"))
					return
				}
				kind := webrtc.SDPTypeOffer
				if m.Type == "answer" {
					kind = webrtc.SDPTypeAnswer
				}
				if e := pc.SetRemoteDescription(webrtc.SessionDescription{Type: kind, SDP: m.SDP}); e != nil {
					errorOut(e)
					return
				}
				if m.Type == "offer" {
					if e := signalSDP("answer", m.Revision); e != nil {
						errorOut(e)
						return
					}
				}
			default:
				errorOut(errors.New("unexpected direct signaling event"))
				return
			}
		}
	}()
	select {
	case report := <-done:
		time.Sleep(150 * time.Millisecond)
		raw, _ := json.Marshal(map[string]interface{}{"type": "peer.file", "size": report.Size, "sha256": report.SHA256, "payload_metered_by_server": false})
		fmt.Println(string(raw))
		return nil
	case e := <-fail:
		return e
	case <-ctx.Done():
		return ctx.Err()
	}
}
