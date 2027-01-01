package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// This file owns process and HTTP setup shared by cmd/daptin E2E tests.

func requireRealE2E(t testing.TB) {
	t.Helper()
	if os.Getenv("DAPTIN_REAL_E2E") != "1" {
		t.Skip("set DAPTIN_REAL_E2E=1 to run end-to-end tests")
	}
}

type daptinE2EFixture struct {
	URL     string
	Client  *http.Client
	Process *transportE2EDaptinProcess
}

// startDaptinE2E provides an isolated server for a single test. Tests that
// restart a server or form a cluster can use startTransportE2EDaptin directly.
func startDaptinE2E(t testing.TB, options transportE2EDaptinOptions) *daptinE2EFixture {
	t.Helper()
	requireRealE2E(t)
	usedPorts := make(map[int]bool, 4)
	port := freeTransportE2EPort(t, usedPorts)
	httpsPort := freeTransportE2EPort(t, usedPorts)
	options.olricPort = freeTransportE2EPortPair(t, usedPorts)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	process := startTransportE2EDaptin(t, port, httpsPort, baseURL, options)
	return &daptinE2EFixture{
		URL: baseURL, Client: &http.Client{Timeout: 20 * time.Second}, Process: process,
	}
}

func transportE2EClusterStarter(t *testing.T, options transportE2EDaptinOptions) (func() *daptinE2EFixture, func() *daptinE2EFixture) {
	t.Helper()
	type address struct{ http, https, cache int }
	var nodes [2]address
	usedPorts := map[int]bool{}
	for index := range nodes {
		nodes[index] = address{
			http: freeTransportE2EPort(t, usedPorts), https: freeTransportE2EPort(t, usedPorts),
			cache: freeTransportE2EPortPair(t, usedPorts),
		}
	}
	peerStarted := false
	startNode := func(index int) *daptinE2EFixture {
		nodeOptions := options
		addr := nodes[index]
		nodeOptions.olricPort = addr.cache
		if index == 1 || peerStarted {
			nodeOptions.olricPeers = fmt.Sprintf("127.0.0.1:%d", nodes[1-index].cache+1)
		}
		base := fmt.Sprintf("http://127.0.0.1:%d", addr.http)
		process := startTransportE2EDaptin(t, addr.http, addr.https, base, nodeOptions)
		return &daptinE2EFixture{URL: base, Client: &http.Client{Timeout: 20 * time.Second}, Process: process}
	}
	return func() *daptinE2EFixture { return startNode(0) }, func() *daptinE2EFixture {
		node := startNode(1)
		peerStarted = true
		return node
	}
}

func (fixture *daptinE2EFixture) SignupAdmin(t testing.TB) string {
	t.Helper()
	return transportE2ESignupSigninAdmin(t, fixture.Client, fixture.URL)
}

type transportE2EDaptinOptions struct {
	databaseType     string
	connectionString string
	olricPort        int
	olricPeers       string
	schema           string
}

type transportE2EDaptinProcess struct {
	processGroupID int
	httpsURL       string
	stop           func(syscall.Signal) error
	stopOnce       sync.Once
	stopErr        error
	logs           *lockedTransportE2EBuffer
	exited         chan struct{}
	exitErr        error
}

func (process *transportE2EDaptinProcess) stopProcess() {
	_ = process.stopWithSignal(syscall.SIGTERM)
}

func (process *transportE2EDaptinProcess) stopWithSignal(signal syscall.Signal) error {
	process.stopOnce.Do(func() {
		process.stopErr = process.stop(signal)
	})
	return process.stopErr
}

func startTransportE2EDaptin(t testing.TB, port int, httpsPort int, baseURL string, requested ...transportE2EDaptinOptions) *transportE2EDaptinProcess {
	t.Helper()
	if len(requested) > 1 {
		t.Fatal("start Daptin E2E accepts at most one options value")
	}

	tmpDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpDir, "storage"), 0o755); err != nil {
		t.Fatalf("create daptin storage: %v", err)
	}
	options := transportE2EDaptinOptions{
		databaseType: "sqlite3", connectionString: filepath.Join(tmpDir, "daptin.db"),
	}
	if len(requested) == 1 {
		provided := requested[0]
		if provided.databaseType != "" {
			options.databaseType = provided.databaseType
		}
		if provided.connectionString != "" {
			options.connectionString = provided.connectionString
		}
		options.olricPort = provided.olricPort
		options.olricPeers = provided.olricPeers
		options.schema = provided.schema
	}
	if options.databaseType == "" || options.connectionString == "" {
		t.Fatal("Daptin E2E database type and connection string are required")
	}
	if options.schema != "" {
		if err := os.WriteFile(filepath.Join(tmpDir, "schema_transport_e2e.yaml"), []byte(options.schema), 0o600); err != nil {
			t.Fatalf("write Daptin E2E schema: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	logs := &lockedTransportE2EBuffer{}
	runtimeMode := os.Getenv("DAPTIN_E2E_RUNTIME")
	if runtimeMode == "" {
		runtimeMode = "test"
	}
	arguments := []string{"run", "./cmd/daptin",
		"-port", fmt.Sprintf("127.0.0.1:%d", port),
		"-https_port", fmt.Sprintf("127.0.0.1:%d", httpsPort),
		"-db_type", options.databaseType,
		"-db_connection_string", options.connectionString,
		"-local_storage_path", filepath.Join(tmpDir, "storage"),
		"-runtime", runtimeMode,
		"-log_level", "error",
	}
	if options.olricPort > 0 {
		arguments = append(arguments, "-olric_port", fmt.Sprint(options.olricPort))
	}
	if options.olricPeers != "" {
		arguments = append(arguments, "-olric_bind_addr", "127.0.0.1", "-olric_peers", options.olricPeers)
	}
	command := "go"
	if binary := os.Getenv("DAPTIN_E2E_BINARY"); binary != "" {
		command = binary
		arguments = arguments[2:]
	}
	cmd := exec.CommandContext(ctx, command, arguments...)
	if options.schema != "" {
		cmd.Env = transportE2EEnvironment("DAPTIN_SCHEMA_FOLDER", tmpDir)
	}
	cmd.Stdout = logs
	cmd.Stderr = logs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start daptin: %v", err)
	}
	process := &transportE2EDaptinProcess{processGroupID: cmd.Process.Pid, httpsURL: fmt.Sprintf("https://127.0.0.1:%d", httpsPort), logs: logs, exited: make(chan struct{})}
	go func() {
		process.exitErr = cmd.Wait()
		close(process.exited)
		if process.exitErr != nil && os.Getenv("DAPTIN_E2E_DIAGNOSTICS") != "" {
			process.captureExitSockets(t.Name(), baseURL)
		}
	}()

	process.stop = func(signal syscall.Signal) error {
		defer cancel()
		select {
		case <-process.exited:
			return process.exitErr
		default:
		}
		_ = syscall.Kill(-cmd.Process.Pid, signal)
		select {
		case <-process.exited:
			return process.exitErr
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-process.exited
			return fmt.Errorf("Daptin did not exit within 10 seconds of %s", signal)
		}
	}
	t.Cleanup(process.stopProcess)
	t.Cleanup(func() {
		if t.Failed() {
			process.captureFailure(t, baseURL)
		}
	})
	deadline := time.Now().Add(2 * time.Minute)
	startupCtx, stopStartup := context.WithDeadline(ctx, deadline)
	defer stopStartup()
	startupClient := &http.Client{Timeout: 5 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-process.exited:
			cancel()
			t.Fatalf("daptin exited before readiness: %v\n%s", process.exitErr, redactTransportE2EDiagnostics(logs.String()))
		default:
		}
		request, _ := http.NewRequestWithContext(startupCtx, http.MethodGet, baseURL+"/api/world", nil)
		resp, err := startupClient.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode < 500 {

				return process
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("daptin did not become ready\n%s", redactTransportE2EDiagnostics(logs.String()))
	return nil
}

func transportE2EEnvironment(name, value string) []string {
	prefix := name + "="
	environment := os.Environ()
	result := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return append(result, prefix+value)
}

func transportE2ESignupSigninAdmin(t testing.TB, client *http.Client, baseURL string) string {
	t.Helper()

	email := fmt.Sprintf("admin-%d@test.local", time.Now().UnixNano())
	password := "testpass123"
	transportE2EPostJSON(t, client, baseURL+"/action/user_account/signup", "", map[string]interface{}{
		"attributes": map[string]interface{}{
			"email":           email,
			"password":        password,
			"passwordConfirm": password,
			"name":            "E2E Admin",
		},
	})

	signin := transportE2EPostJSON(t, client, baseURL+"/action/user_account/signin", "", map[string]interface{}{
		"attributes": map[string]interface{}{
			"email":    email,
			"password": password,
		},
	})
	token, ok := transportE2EFindString(signin, "value")
	if !ok || token == "" {
		t.Fatalf("signin response did not include token: %#v", signin)
	}

	transportE2EPostJSON(t, client, baseURL+"/action/world/become_an_administrator", token, map[string]interface{}{})
	waitForAdminRestart(t, client, baseURL)
	return token
}

// Claiming the administrator drains and replaces the process. Observe both
// readiness transitions so subsequent tests cannot accidentally use bootstrap state.
func waitForAdminRestart(t testing.TB, client *http.Client, baseURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := observeAdminRestart(ctx, client, baseURL, 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

// Keep the transition assertion while retaining bounded probe history. A failed
// connection is not evidence that the process itself exited or re-executed.
func observeAdminRestart(ctx context.Context, client *http.Client, baseURL string, interval time.Duration) error {
	sawDraining := false
	attempts := 0
	history := []string{}
	previous := ""
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		probeCtx, cancel := context.WithCancel(ctx)
		request, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/ready", nil)
		start := time.Now()
		var addressesMu sync.Mutex
		local, remote := "", ""
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			addressesMu.Lock()
			local = info.Conn.LocalAddr().String()
			remote = info.Conn.RemoteAddr().String()
			addressesMu.Unlock()
		}}
		request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
		response, err := client.Do(request)
		attempts++
		observation := ""
		if err != nil {
			sawDraining = true
			observation = fmt.Sprintf("request error: %v", err)
		} else {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 512))
			_ = response.Body.Close()
			observation = fmt.Sprintf("HTTP %d body=%q read_error=%v", response.StatusCode, body, readErr)
			if response.StatusCode != http.StatusOK {
				sawDraining = true
			} else if sawDraining {
				cancel()
				return nil
			}
		}
		cancel()
		addressesMu.Lock()
		socket := fmt.Sprintf(" local=%s remote=%s", local, remote)
		selfConnected := local != "" && local == remote
		addressesMu.Unlock()
		if selfConnected {
			history = append(history, "self-connected readiness socket:"+socket)
		}
		if observation != previous {
			history = append(history, fmt.Sprintf("%s duration=%s %s", start.UTC().Format(time.RFC3339Nano), time.Since(start), observation+socket))
			previous = observation
		}
		if len(history) > 16 {
			history = history[len(history)-16:]
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Daptin did not drain and become ready after administrator claim (observed drain: %v; probes: %d): %w\n%s", sawDraining, attempts, ctx.Err(), strings.Join(history, "\n"))
		case <-ticker.C:
		}
	}
}

func (p *transportE2EDaptinProcess) exitDescription() string {
	if p.exited == nil {
		return "untracked"
	}
	select {
	case <-p.exited:
		return fmt.Sprintf("exited: %v", p.exitErr)
	default:
		return "running"
	}
}

// Capture kernel socket state immediately after an unexpected exit; TIME_WAIT
// evidence may be gone by the two-minute readiness deadline.
func (p *transportE2EDaptinProcess) captureExitSockets(name, baseURL string) {
	directory := os.Getenv("DAPTIN_E2E_DIAGNOSTICS")
	_ = os.MkdirAll(directory, 0700)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(baseURL, "http://"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, _ := exec.CommandContext(ctx, "netstat", "-an").CombinedOutput()
	text := fmt.Sprintf("process_group=%d %s\n", p.processGroupID, p.exitDescription())
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "."+port+" ") || strings.Contains(line, ":"+port+" ") {
			text += line + "\n"
		}
	}
	path := filepath.Join(directory, fmt.Sprintf("%s-%d.exit-sockets.log", strings.ReplaceAll(name, "/", "_"), p.processGroupID))
	_ = os.WriteFile(path, []byte(text), 0600)
}

func (p *transportE2EDaptinProcess) captureFailure(t testing.TB, baseURL string) {
	t.Helper()
	beforeDump := p.exitDescription()
	dumped := false
	t.Logf("Daptin process group %d: %s", p.processGroupID, beforeDump)
	directory := os.Getenv("DAPTIN_E2E_DIAGNOSTICS")
	if directory == "" {
		t.Logf("Daptin failure log:\n%s", redactTransportE2EDiagnostics(p.logs.String()))
		return
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Logf("create diagnostics: %v", err)
		return
	}
	listener := ""
	if tool, err := exec.LookPath("lsof"); err == nil {
		_, port, _ := net.SplitHostPort(strings.TrimPrefix(baseURL, "http://"))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		output, _ := exec.CommandContext(ctx, tool, "-nP", "-iTCP:"+port).CombinedOutput()
		cancel()
		listener = string(output)
	}

	if tool, err := exec.LookPath("netstat"); err == nil {
		_, port, _ := net.SplitHostPort(strings.TrimPrefix(baseURL, "http://"))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		output, _ := exec.CommandContext(ctx, tool, "-an").CombinedOutput()
		cancel()
		for _, line := range strings.Split(string(output), "\n") {
			if strings.Contains(line, "."+port+" ") || strings.Contains(line, ":"+port+" ") {
				listener += line + "\n"
			}
		}
	}
	if p.exitDescription() == "running" {
		dumped = true
		_ = syscall.Kill(-p.processGroupID, syscall.SIGQUIT)
		select {
		case <-p.exited:
		case <-time.After(2 * time.Second):
		}
	}
	text := redactTransportE2EDiagnostics(p.logs.String())
	path := filepath.Join(directory, fmt.Sprintf("%s-%d.log", strings.ReplaceAll(t.Name(), "/", "_"), p.processGroupID))
	if err := os.WriteFile(path, []byte(fmt.Sprintf("process_group=%d status_before_dump=%s status_after_dump=%s diagnostic_SIGQUIT=%t\n", p.processGroupID, beforeDump, p.exitDescription(), dumped)+listener+"\n"+text), 0600); err != nil {
		t.Logf("write diagnostics: %v", err)
	} else {
		t.Logf("Daptin failure diagnostics: %s", path)
	}
}

func redactTransportE2EDiagnostics(text string) string {
	text = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`).ReplaceAllString(text, "[private key redacted]")
	return regexp.MustCompile(`(?:Bearer |[?&]token=)eyJ[A-Za-z0-9._-]+`).ReplaceAllString(text, "[token redacted]")
}

func transportE2EPostJSON(t testing.TB, client *http.Client, url string, token string, payload interface{}) interface{} {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal request payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	if strings.Contains(url, "/api/") {
		req.Header.Set("Content-Type", "application/vnd.api+json")
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return transportE2EDoJSON(t, client, req)
}

func transportE2EGetJSON(t testing.TB, client *http.Client, url string, token string) interface{} {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return transportE2EDoJSON(t, client, req)
}

func transportE2EDoJSON(t testing.TB, client *http.Client, req *http.Request) interface{} {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", req.Method, req.URL.String(), err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		t.Fatalf("%s %s returned %d: %s", req.Method, req.URL.String(), resp.StatusCode, string(body))
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var decoded interface{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("%s %s returned invalid JSON: %v\n%s", req.Method, req.URL.String(), err, string(body))
	}
	return decoded
}

func transportE2EReferenceID(t testing.TB, response interface{}) string {
	t.Helper()
	if ref, ok := transportE2EFindString(response, "reference_id"); ok && ref != "" {
		return ref
	}
	t.Fatalf("response did not include reference_id: %#v", response)
	return ""
}

func transportE2EFindString(value interface{}, key string) (string, bool) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for k, v := range typed {
			if strings.EqualFold(k, key) {
				if str, ok := v.(string); ok {
					return str, true
				}
			}
			if str, ok := transportE2EFindString(v, key); ok {
				return str, true
			}
		}
	case []interface{}:
		for _, item := range typed {
			if str, ok := transportE2EFindString(item, key); ok {
				return str, true
			}
		}
	}
	return "", false
}

// Keep allocations disjoint across fixtures until their cleanup has stopped
// every child. A cluster member may bind long after allocation, and an exec
// restart temporarily releases listeners. Per-fixture maps cannot protect
// those windows from other scenarios in the same test process.
var transportE2EPorts = struct {
	sync.Mutex
	used map[int]bool
}{used: map[int]bool{}}

func freeTransportE2EPort(t testing.TB, used map[int]bool) int {
	t.Helper()
	transportE2EPorts.Lock()
	defer transportE2EPorts.Unlock()
	for attempt := 0; attempt < 100; attempt++ {
		listener, err := net.Listen("tcp", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		if !used[port] && !transportE2EPorts.used[port] {
			used[port] = true
			transportE2EPorts.used[port] = true
			t.Cleanup(func() {
				transportE2EPorts.Lock()
				defer transportE2EPorts.Unlock()
				delete(transportE2EPorts.used, port)
			})
			return port
		}
	}
	t.Fatal("allocate distinct Daptin E2E port")
	return 0
}

func freeTransportE2EPortPair(t testing.TB, used map[int]bool) int {
	t.Helper()
	transportE2EPorts.Lock()
	defer transportE2EPorts.Unlock()
	for attempt := 0; attempt < 100; attempt++ {
		first, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := first.Addr().(*net.TCPAddr).Port
		if port == 65535 || used[port] || used[port+1] || transportE2EPorts.used[port] || transportE2EPorts.used[port+1] {
			_ = first.Close()
			continue
		}
		available := transportE2EMembershipPortAvailable(port + 1)
		_ = first.Close()
		if !available {
			continue
		}
		used[port] = true
		used[port+1] = true
		transportE2EPorts.used[port] = true
		transportE2EPorts.used[port+1] = true
		t.Cleanup(func() {
			transportE2EPorts.Lock()
			defer transportE2EPorts.Unlock()
			delete(transportE2EPorts.used, port)
			delete(transportE2EPorts.used, port+1)
		})
		return port
	}
	t.Fatal("allocate adjacent Daptin E2E ports")
	return 0
}

func transportE2EMembershipPortAvailable(port int) bool {
	address := net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
	tcp, err := net.Listen("tcp4", address)
	if err != nil {
		return false
	}
	defer tcp.Close()
	// Memberlist binds both transports on the membership port. Probe the
	// same loopback address as the child while both TCP listeners are held.
	udp, err := net.ListenPacket("udp4", address)
	if err != nil {
		return false
	}
	defer udp.Close()
	return true
}

type lockedTransportE2EBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedTransportE2EBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedTransportE2EBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
