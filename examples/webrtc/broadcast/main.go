// Deterministic WHIP/WHEP client over Daptin's ordinary authorization and actions.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	pionmedia "github.com/pion/webrtc/v4/pkg/media"
)

func run() error {
	base := flag.String("url", os.Getenv("DAPTIN_URL"), "Daptin URL")
	protocol := flag.String("protocol", "whep", "whip or whep")
	source := flag.String("source", "", "room ID for WHIP, stream ID for WHEP")
	ivf := flag.String("ivf", "", "local VP8 IVF clip for a video-only WHIP publisher")
	seconds := flag.Int("seconds", 3, "runtime, 1 through 20 seconds")
	flag.Parse()
	token := os.Getenv("DAPTIN_TOKEN")
	if token == "" || *source == "" || *base == "" || *seconds < 1 || *seconds > 20 || (*protocol != "whip" && *protocol != "whep") {
		return errors.New("url, token, source, protocol and bounded runtime required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*seconds+12)*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 10 * time.Second}
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
		return err
	}
	defer pc.Close()
	var received, sent atomic.Int64
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			if _, _, err := track.ReadRTP(); err != nil {
				return
			}
			received.Add(1)
		}
	})
	var track *webrtc.TrackLocalStaticSample
	frames := [][]byte{}
	interval := time.Duration(0)
	if *protocol == "whip" {
		file, err := os.Open(*ivf)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(file, (4<<20)+1))
		_ = file.Close()
		if err != nil {
			return err
		}
		if len(data) < 44 || len(data) > 4<<20 || string(data[:4]) != "DKIF" || string(data[8:12]) != "VP80" {
			return errors.New("provide a VP8 IVF file up to 4 MiB")
		}
		denominator, numerator := binary.LittleEndian.Uint32(data[16:20]), binary.LittleEndian.Uint32(data[20:24])
		if denominator == 0 || numerator == 0 {
			return errors.New("invalid IVF frame rate")
		}
		interval = time.Duration(float64(time.Second) * float64(numerator) / float64(denominator))
		if interval < time.Millisecond || interval > time.Second {
			return errors.New("unsupported IVF frame rate")
		}
		for offset := 32; offset < len(data); {
			if offset+12 > len(data) {
				return errors.New("truncated IVF header")
			}
			size := int(binary.LittleEndian.Uint32(data[offset : offset+4]))
			offset += 12
			if size <= 0 || size > len(data)-offset {
				return errors.New("invalid IVF frame length")
			}
			frames = append(frames, data[offset:offset+size])
			offset += size
		}
		if len(frames) == 0 {
			return errors.New("empty IVF file")
		}
		track, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "video-"+uuid.NewString(), "harness")
		if err != nil {
			return err
		}
		sender, err := pc.AddTrack(track)
		if err != nil {
			return err
		}
		go func() {
			for {
				if _, _, err := sender.ReadRTCP(); err != nil {
					return
				}
			}
		}()
	} else {
		if _, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			return err
		}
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
	endpoint := strings.TrimRight(*base, "/") + "/rtc/streams/" + *source + "/whep"
	if *protocol == "whip" {
		endpoint = strings.TrimRight(*base, "/") + "/rtc/rooms/" + *source + "/whip"
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(pc.LocalDescription().SDP))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/sdp")
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
	_ = response.Body.Close()
	if err != nil {
		return err
	}
	if response.StatusCode != 201 {
		return fmt.Errorf("broadcast admission: HTTP %d", response.StatusCode)
	}
	if len(data) > 64<<10 {
		return errors.New("oversized SDP answer")
	}
	origin, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	location, err := url.Parse(response.Header.Get("Location"))
	if err != nil || location.String() == "" {
		return errors.New("missing broadcast Location")
	}
	location = origin.ResolveReference(location)
	if location.Scheme != origin.Scheme || location.Host != origin.Host {
		return errors.New("session Location changed origin")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		req, _ := http.NewRequestWithContext(cleanup, "DELETE", location.String(), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if response, err := client.Do(req); err == nil {
			_ = response.Body.Close()
		}
	}()
	connected := make(chan struct{}, 1)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	if err = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(data)}); err != nil {
		return err
	}
	select {
	case <-connected:
	case <-ctx.Done():
		return ctx.Err()
	}
	timer := time.NewTimer(time.Duration(*seconds) * time.Second)
	defer timer.Stop()
	if track != nil {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		i := 0
		running := true
		for running {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				running = false
			case <-ticker.C:
				if err = track.WriteSample(pionmedia.Sample{Data: frames[i%len(frames)], Duration: interval}); err != nil {
					return err
				}
				i++
				sent.Add(1)
			}
		}
	} else {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if received.Load() == 0 {
			return errors.New("WHEP harness received no media")
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"protocol": *protocol, "session": location.Path, "received_packets": received.Load(), "sent_frames": sent.Load(), "seconds": *seconds, "answer_bytes": len(data)})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
