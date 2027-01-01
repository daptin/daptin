package rtc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/daptin/daptin/server/auth"
)

// ProxyRTC retains ordinary bearer authentication and resource checks on both
// nodes. The target comes from the protected SQL owner and its live Olric advertisement.
func (s *Service) ProxyRTC(w http.ResponseWriter, r *http.Request, table, ref string) bool {
	user, _ := r.Context().Value("user").(*auth.SessionUser)
	target, err := s.store.RouteSource(r.Context(), table, ref, user)
	if err != nil {
		httpError(w, err)
		return true
	}
	if target == "" {
		return false
	}
	// Via only bounds routing loops. It supplies no identity or privilege.
	if strings.Contains(r.Header.Get("Via"), "daptin-rtc") {
		httpError(w, resourceRTCError(503))
		return true
	}
	origin, err := url.Parse(target)
	if err != nil {
		httpError(w, err)
		return true
	}
	proxy := httputil.NewSingleHostReverseProxy(origin)
	original := proxy.Director
	proxy.Director = func(req *http.Request) {
		original(req)
		req.Header.Set("Via", "1.1 daptin-rtc")
		req.Header.Set("Accept-Encoding", "identity")
	}
	proxy.Transport = &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 20 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second, IdleConnTimeout: 20 * time.Second}
	defer proxy.Transport.(*http.Transport).CloseIdleConnections()
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { http.Error(w, "RTC owner unavailable", 503) }
	proxy.ServeHTTP(w, r)
	return true
}

// Worker tokens authenticate an explicit backend-selected account using Daptin's
// established JWT issuer. They are never persisted, returned or selected by input.
func (s *Service) SetWorkerTokenIssuer(issuer func(context.Context, *auth.SessionUser) (string, error)) {
	s.workerToken = issuer
}
func (s *Service) ForwardMedia(ctx context.Context, user *auth.SessionUser, table, source, job string) (bool, error) {
	if table != "rtc_session" && table != "rtc_stream" {
		return false, nil
	}
	target, err := s.store.RouteSource(ctx, table, source, user)
	if err != nil {
		return false, err
	}
	if target == "" {
		return false, nil
	}
	if s.workerToken == nil {
		return true, errors.New("RTC worker routing is not configured")
	}
	token, err := s.workerToken(ctx, user)
	if err != nil {
		return true, err
	}
	body, _ := json.Marshal(map[string]interface{}{"attributes": map[string]interface{}{"media_job_id": job}})
	req, err := http.NewRequestWithContext(ctx, "POST", target+"/action/media_job/process", bytes.NewReader(body))
	if err != nil {
		return true, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return true, err
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return true, errors.New("RTC owner rejected media execution")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (4<<20)+1))
	if err != nil || len(data) > 4<<20 {
		return true, errors.New("RTC media response exceeded its limit")
	}
	var receipts []struct {
		ResponseType string
		Attributes   map[string]interface{}
	}
	if json.Unmarshal(data, &receipts) != nil {
		return true, errors.New("invalid RTC media action response")
	}
	for _, receipt := range receipts {
		if receipt.ResponseType == "media.job" && receipt.Attributes["reference_id"] == job {
			return true, nil
		}
	}
	return true, errors.New("RTC media action returned no job receipt")
}
