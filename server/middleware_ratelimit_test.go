package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buraksezer/olric"
	olricConfig "github.com/buraksezer/olric/config"
	"github.com/gin-gonic/gin"
)

func TestParseRateConfig(t *testing.T) {
	config, err := ParseRateConfig(`{"version":"1","limits":{"/api/widgets":25,"example.com/assets/app.js":10,"example.com/":5}}`)
	if err != nil {
		t.Fatalf("ParseRateConfig: %v", err)
	}
	if config.Version != "1" || config.Limits["/api/widgets"] != 25 {
		t.Fatalf("unexpected config: %#v", config)
	}
}

func TestParseRateConfigRejectsInvalidValues(t *testing.T) {
	tests := []string{
		`{"version":"2","limits":{}}`,
		`{"version":"1","limits":{"widgets":10}}`,
		`{"version":"1","limits":{"/api/widgets?admin=true":10}}`,
		`{"version":"1","limits":{"/api/widgets":0}}`,
		`{"version":"1","limits":{"/api/widgets":-1}}`,
		fmt.Sprintf(`{"version":"1","limits":{"/api/widgets":%d}}`, maxRatePerSecond+1),
		`not-json`,
	}
	for _, value := range tests {
		if _, err := ParseRateConfig(value); err == nil {
			t.Errorf("ParseRateConfig(%q) unexpectedly succeeded", value)
		}
	}
}

func TestRateLimiterEnforcesConfiguredPathAndIgnoresQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(newTestRateLimiter(RateConfig{
		Version: "1",
		Limits:  map[string]int{"/rate-test-backend": 1},
	}, nil, false))
	router.GET("/rate-test-backend", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	first := performRateLimitRequest(router, "example.test", "/rate-test-backend?request=1")
	if first.Code != http.StatusNoContent {
		t.Fatalf("first status = %d, want %d", first.Code, http.StatusNoContent)
	}
	second := performRateLimitRequest(router, "example.test", "/rate-test-backend?request=2")
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want %d", second.Code, http.StatusTooManyRequests)
	}
	if got := second.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("X-RateLimit-Remaining = %q, want 0", got)
	}
	if got := second.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	if got := second.Header().Get("X-RateLimit-Limit"); got != "1" {
		t.Fatalf("X-RateLimit-Limit = %q, want 1", got)
	}
	if got := second.Header().Get("X-RateLimit-Reset"); got == "" {
		t.Fatal("X-RateLimit-Reset is empty")
	}
	if !strings.Contains(second.Body.String(), `"status":"429"`) {
		t.Fatalf("429 body = %q", second.Body.String())
	}
}

func TestSubsiteRateLimiterUsesHostAndPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(newTestRateLimiter(RateConfig{
		Version: "1",
		Limits:  map[string]int{"limited.example/rate-test-subsite": 1},
	}, nil, true))
	router.GET("/rate-test-subsite", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	if got := performRateLimitRequest(router, "limited.example", "/rate-test-subsite").Code; got != http.StatusNoContent {
		t.Fatalf("first limited-host status = %d, want %d", got, http.StatusNoContent)
	}
	if got := performRateLimitRequest(router, "limited.example", "/rate-test-subsite").Code; got != http.StatusTooManyRequests {
		t.Fatalf("second limited-host status = %d, want %d", got, http.StatusTooManyRequests)
	}
	if got := performRateLimitRequest(router, "other.example", "/rate-test-subsite").Code; got != http.StatusNoContent {
		t.Fatalf("other-host status = %d, want %d", got, http.StatusNoContent)
	}
}

func TestRateLimiterSharesAllowanceThroughOlric(t *testing.T) {
	client := startRateLimitTestOlric(t)
	config := RateConfig{Version: "1", Limits: map[string]int{"/rate-test-cluster": 1}}
	newRouter := func() *gin.Engine {
		router := gin.New()
		router.Use(newTestRateLimiter(config, client, false))
		router.GET("/rate-test-cluster", func(c *gin.Context) { c.Status(http.StatusNoContent) })
		return router
	}

	if got := performRateLimitRequest(newRouter(), "example.test", "/rate-test-cluster").Code; got != http.StatusNoContent {
		t.Fatalf("first member status = %d, want %d", got, http.StatusNoContent)
	}
	if got := performRateLimitRequest(newRouter(), "example.test", "/rate-test-cluster").Code; got != http.StatusTooManyRequests {
		t.Fatalf("second member status = %d, want %d", got, http.StatusTooManyRequests)
	}
}

func TestRateLimiterIgnoresForwardedClientIdentity(t *testing.T) {
	for _, storage := range []string{"local", "olric"} {
		t.Run(storage, func(t *testing.T) {
			var counter olric.DMap
			if storage == "olric" {
				counter = startRateLimitTestOlric(t)
			}
			for _, subsite := range []bool{false, true} {
				for _, header := range []string{"X-Forwarded-For", "X-Real-IP"} {
					for _, peer := range []string{"192.0.2.1", "2001:db8::1"} {
						t.Run(fmt.Sprintf("subsite=%t/%s/%s", subsite, header, peer), func(t *testing.T) {
							path := fmt.Sprintf("/rate-test-forwarded/%t/%s", subsite, header)
							route := path
							if subsite {
								route = "example.test" + path
							}
							router := gin.New() // Keep Gin's default trust of proxy headers.
							router.Use(newTestRateLimiter(RateConfig{Version: "1", Limits: map[string]int{route: 2}}, counter, subsite))
							calls := 0
							router.GET(path, func(c *gin.Context) {
								calls++
								c.Status(http.StatusNoContent)
							})
							for i, want := range []int{http.StatusNoContent, http.StatusNoContent, http.StatusTooManyRequests, http.StatusTooManyRequests} {
								request := httptest.NewRequest(http.MethodGet, path, nil)
								request.Host = "example.test"
								request.RemoteAddr = net.JoinHostPort(peer, strconv.Itoa(1234+i))
								request.Header.Set(header, fmt.Sprintf("198.51.100.%d", i+1))
								response := httptest.NewRecorder()
								router.ServeHTTP(response, request)
								if response.Code != want {
									t.Fatalf("request %d with rotated header and source port: status=%d, want %d", i+1, response.Code, want)
								}
							}
							if calls != 2 {
								t.Fatalf("downstream calls=%d, want 2", calls)
							}
							// A distinct network peer gets its own allowance even with the same header.
							request := httptest.NewRequest(http.MethodGet, path, nil)
							request.Host = "example.test"
							request.RemoteAddr = net.JoinHostPort("203.0.113.2", "1234")
							request.Header.Set(header, "198.51.100.4")
							response := httptest.NewRecorder()
							router.ServeHTTP(response, request)
							if response.Code != http.StatusNoContent {
								t.Fatalf("distinct peer status=%d, want %d", response.Code, http.StatusNoContent)
							}
						})
					}
				}
			}
		})
	}
}

func TestRateLimiterConcurrentRequestsAcrossOlricMembers(t *testing.T) {
	firstAddress, firstMembership, firstEmbedded := startRateLimitTestNode(t, "")
	secondAddress, _, secondEmbedded := startRateLimitTestNode(t, firstMembership)
	deadline := time.Now().Add(10 * time.Second)
	for {
		members, err := firstEmbedded.Members(context.Background())
		if err == nil && len(members) == 2 {
			firstRouting, firstErr := firstEmbedded.RoutingTable(context.Background())
			secondRouting, secondErr := secondEmbedded.RoutingTable(context.Background())
			owners := make(map[string]bool)
			for _, route := range firstRouting {
				if len(route.PrimaryOwners) > 0 {
					owners[route.PrimaryOwners[len(route.PrimaryOwners)-1]] = true
				}
			}
			if firstErr == nil && secondErr == nil && owners[firstAddress] && owners[secondAddress] && reflect.DeepEqual(firstRouting, secondRouting) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Olric membership/routing did not converge: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	addresses := []string{firstAddress, secondAddress}
	counters := make([]olric.DMap, len(addresses))
	for i, address := range addresses {
		client, err := olric.NewClusterClient([]string{address}, olric.WithRoutingTableFetchInterval(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = client.Close(ctx)
		})
		counter, err := client.NewDMap(rateLimitDMapName)
		if err != nil {
			t.Fatal(err)
		}
		counters[i] = counter
	}

	for _, test := range []struct {
		name    string
		route   string
		subsite bool
	}{
		{"backend", "/rate-test-cluster-burst", false},
		{"subsite", "example.test/rate-test-cluster-burst", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := RateConfig{Version: "1", Limits: map[string]int{test.route: 500}}
			routers := make([]*gin.Engine, len(counters))
			for i, counter := range counters {
				router := gin.New()
				router.Use(newTestRateLimiter(config, counter, test.subsite))
				router.GET("/rate-test-cluster-burst", func(c *gin.Context) { c.Status(http.StatusNoContent) })
				routers[i] = router
			}
			const requests = 700
			statuses := make([]int, requests)
			start := make(chan struct{})
			workers := make(chan struct{}, 80)
			var wg sync.WaitGroup
			for i := range statuses {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					workers <- struct{}{}
					defer func() { <-workers }()
					statuses[i] = performRateLimitRequest(routers[i%2], "example.test", "/rate-test-cluster-burst").Code
				}(i)
			}
			close(start)
			wg.Wait()
			allowed, denied := 0, 0
			for _, status := range statuses {
				switch status {
				case http.StatusNoContent:
					allowed++
				case http.StatusTooManyRequests:
					denied++
				default:
					t.Fatalf("unexpected status %d", status)
				}
			}
			if allowed != 500 || denied != requests-500 {
				t.Fatalf("across two members: allowed=%d denied=%d, want 500 and %d", allowed, denied, requests-500)
			}
		})
	}
}

func newTestRateLimiter(config RateConfig, counter olric.DMap, subsite bool) gin.HandlerFunc {
	routeKey := func(c *gin.Context) string {
		return strings.Split(c.Request.RequestURI, "?")[0]
	}
	if subsite {
		routeKey = func(c *gin.Context) string {
			return c.Request.Host + strings.Split(c.Request.RequestURI, "?")[0]
		}
	}
	fixedNow := func() time.Time { return time.Unix(1_785_432_000, 0) }
	return createRateLimiterMiddleware(config, counter, routeKey, fixedNow)
}

func performRateLimitRequest(handler http.Handler, host, target string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.Host = host
	request.RemoteAddr = "192.0.2.1:1234"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func startRateLimitTestOlric(t *testing.T) olric.DMap {
	t.Helper()
	address, _, _ := startRateLimitTestNode(t, "")
	client, err := olric.NewClusterClient([]string{address})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Close(ctx)
	})
	counter, err := client.NewDMap(rateLimitDMapName)
	if err != nil {
		t.Fatal(err)
	}
	return counter
}

func startRateLimitTestNode(t *testing.T, peer string) (string, string, *olric.EmbeddedClient) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	// Keep the command port reserved while checking both memberlist sockets.
	var membershipPort int
	for attempt := 0; attempt < 100; attempt++ {
		tcp, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			_ = listener.Close()
			t.Fatal(err)
		}
		udp, err := net.ListenPacket("udp4", tcp.Addr().String())
		_ = tcp.Close()
		if err == nil {
			membershipPort = udp.LocalAddr().(*net.UDPAddr).Port
			_ = udp.Close()
			break
		}
	}
	_ = listener.Close()
	if membershipPort == 0 {
		t.Fatal("no TCP/UDP membership port available")
	}

	started := make(chan struct{})
	config := olricConfig.New("local")
	config.BindAddr = "127.0.0.1"
	config.BindPort = port
	config.MemberlistConfig.BindAddr = "127.0.0.1"
	config.MemberlistConfig.BindPort = membershipPort
	config.MemberlistConfig.Name = net.JoinHostPort(config.BindAddr, strconv.Itoa(config.BindPort))
	if peer != "" {
		config.Peers = []string{peer}
	}
	config.LogOutput = nil
	config.Started = func() { close(started) }
	embedded, err := olric.New(config)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- embedded.Start() }()
	select {
	case <-started:
	case err := <-errCh:
		t.Fatalf("Olric startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Olric")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = embedded.Shutdown(ctx)
	})
	return config.MemberlistConfig.Name, net.JoinHostPort(config.BindAddr, strconv.Itoa(membershipPort)), embedded.NewEmbeddedClient()
}

// A paused member still accepts TCP; it must not hold every HTTP request
// through the cache client's socket retries before the local limiter can run.
type stalledRateCounter struct{ olric.DMap }

func (stalledRateCounter) Put(ctx context.Context, _ string, _ interface{}, _ ...olric.PutOption) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return context.DeadlineExceeded
	}
}
func TestRateLimiterStalledMemberUsesBoundedLocalAllowance(t *testing.T) {
	router := gin.New()
	router.Use(newTestRateLimiter(RateConfig{Version: "1", Limits: map[string]int{"/rate-test-stall": 1}}, stalledRateCounter{}, false))
	calls := 0
	router.GET("/rate-test-stall", func(c *gin.Context) { calls++; c.Status(http.StatusNoContent) })
	started := time.Now()
	for _, want := range []int{http.StatusNoContent, http.StatusTooManyRequests} {
		if got := performRateLimitRequest(router, "example.test", "/rate-test-stall").Code; got != want {
			t.Fatalf("status=%d want=%d", got, want)
		}
	}
	if calls != 1 {
		t.Fatalf("downstream calls=%d", calls)
	}
	if time.Since(started) > time.Second {
		t.Fatal("cache stall delayed HTTP admission")
	}
}
