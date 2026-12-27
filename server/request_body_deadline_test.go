package server

import (
	"bufio"
	"crypto/tls"
	stdjson "encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
)

func TestBufferedRequestReadDeadline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const timeout = 100 * time.Millisecond
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("TLS=%t", secure), func(t *testing.T) {
			var called atomic.Int64
			router := gin.New()
			router.Use(requestBodyControllerMiddleware(), gzip.Gzip(gzip.DefaultCompression))
			router.Use(bufferedRequestBodyMiddleware(1024, 2048, timeout))
			cruds := map[string]*resource.DbResource{}
			router.Use(meteringPayloadMiddleware(&cruds, 1024, timeout))
			router.Any("/*path", func(c *gin.Context) {
				if _, guarded := c.Get(requestBodyFinishKey); guarded {
					_, err := io.ReadAll(c.Request.Body)
					if !completeRequestBody(c, err) {
						return
					}
				}
				called.Add(1)
				c.String(200, "ok")
			})
			srv := httptest.NewUnstartedServer(router)
			if secure {
				srv.StartTLS()
			} else {
				srv.Start()
			}
			defer srv.Close()
			dial := func() net.Conn {
				t.Helper()
				var conn net.Conn
				var err error
				if secure {
					conn, err = tls.Dial("tcp", srv.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true}) // private test certificate
				} else {
					conn, err = net.Dial("tcp", srv.Listener.Addr().String())
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				return conn
			}
			for _, path := range []string{"/oauth/token", "/oauth/revoke", "/oauth/introspect", "/auth/signin", "/aggregate/probe", "/_config/backend/probe", "/asset/probe/id/file/upload?operation=complete", "/action/world/probe", "/api/probe", "/integration/probe/run", "/track/start/probe", "/graphql"} {
				for _, chunked := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/chunked=%t", path, chunked), func(t *testing.T) {
						conn := dial()
						length, body := "Content-Length: 128", "x"
						if chunked {
							length, body = "Transfer-Encoding: chunked", "1\r\nx\r\n"
						}
						before := called.Load()
						fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: test\r\nAccept-Encoding: gzip\r\n%s\r\n\r\n%s", path, length, body)
						response, err := http.ReadResponse(bufio.NewReader(conn), nil)
						if err != nil {
							t.Fatal(err)
						}
						io.Copy(io.Discard, response.Body)
						response.Body.Close()
						conn.Close()
						if response.StatusCode != 408 || called.Load() != before {
							t.Fatalf("status=%d downstream=%d", response.StatusCode, called.Load()-before)
						}
					})
				}
			}
			// Reject an advertised oversize body before waiting for any bytes.
			conn := dial()
			fmt.Fprint(conn, "POST /oauth/token HTTP/1.1\r\nHost: test\r\nContent-Length: 2048\r\n\r\n")
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			conn.Close()
			if response.StatusCode != 413 {
				t.Fatalf("oversize status=%d", response.StatusCode)
			}
			// The peer need not finish an oversized chunked request before rejection.
			conn = dial()
			fmt.Fprintf(conn, "POST /oauth/token HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n401\r\n%s\r\n", strings.Repeat("x", 1025))
			response, err = http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			conn.Close()
			if response.StatusCode != 413 {
				t.Fatalf("unfinished oversize chunk status=%d", response.StatusCode)
			}
		})
	}
}

func TestBufferedDeadlinePreservesStreamsAndKeepAlive(t *testing.T) {
	const timeout = 50 * time.Millisecond
	router := gin.New()
	router.Use(requestBodyControllerMiddleware(), bufferedRequestBodyMiddleware(1024, 2048, timeout))
	router.POST("/action/probe/run", func(c *gin.Context) {
		c.String(200, "first")
		c.Writer.Flush()
		time.Sleep(4 * timeout)
		c.String(200, "last")
	})
	router.POST("/asset/probe/id/file/upload", func(c *gin.Context) {
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.AbortWithStatus(400)
			return
		}
		c.String(200, string(body))
	})
	srv := httptest.NewServer(router)
	defer srv.Close()
	client := srv.Client()
	for i := 0; i < 2; i++ {
		response, err := client.Post(srv.URL+"/action/probe/run", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || string(body) != "firstlast" {
			t.Fatalf("stream=%q err=%v", body, err)
		}
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		time.Sleep(4 * timeout)
		_, err := io.WriteString(writer, "upload")
		writer.Close()
		done <- err
	}()
	response, err := client.Post(srv.URL+"/asset/probe/id/file/upload?operation=stream", "application/octet-stream", reader)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || string(body) != "upload" {
		t.Fatalf("upload=%q status=%d err=%v", body, response.StatusCode, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBufferedDeadlineFailsClosedWithoutTransportSupport(t *testing.T) {
	router := gin.New()
	router.Use(requestBodyControllerMiddleware(), bufferedRequestBodyMiddleware(1024, 2048, time.Second))
	router.POST("/oauth/token", func(c *gin.Context) { t.Error("unsupported deadline reached handler") })
	recorder := httptest.NewRecorder() // deliberately has no deadline support
	router.ServeHTTP(recorder, httptest.NewRequest("POST", "/oauth/token", strings.NewReader("x")))
	if recorder.Code != 500 {
		t.Fatalf("status=%d", recorder.Code)
	}
}

func TestBufferedDeadlineHTTP2StreamIsolation(t *testing.T) {
	router := gin.New()
	router.Use(requestBodyControllerMiddleware(), gzip.Gzip(gzip.DefaultCompression))
	router.Use(bufferedRequestBodyMiddleware(1024, 2048, 100*time.Millisecond))
	router.POST("/oauth/token", func(c *gin.Context) {
		_, err := io.ReadAll(c.Request.Body)
		if completeRequestBody(c, err) {
			t.Error("incomplete HTTP/2 body reached the operation")
		}
	})
	router.GET("/ping", func(c *gin.Context) { c.String(200, "pong") })
	srv := httptest.NewUnstartedServer(router)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 3 * time.Second
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	var connection net.Conn
	request, _ := http.NewRequest("POST", srv.URL+"/oauth/token", reader)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { connection = info.Conn },
	}))
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.ProtoMajor != 2 || response.StatusCode != 408 {
		t.Fatalf("protocol=%s status=%d", response.Proto, response.StatusCode)
	}
	request, _ = http.NewRequest("GET", srv.URL+"/ping", nil)
	var nextConnection net.Conn
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { nextConnection = info.Conn },
	}))
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.ProtoMajor != 2 || response.StatusCode != 200 || connection != nextConnection {
		t.Fatalf("subsequent stream: protocol=%s status=%d", response.Proto, response.StatusCode)
	}
}

func TestParsedBodyChecksTailBeforeOperation(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		want       int
	}{
		{"stalled tail", "", 408},
		{"oversized tail", strings.Repeat(" ", 1024), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.Use(requestBodyControllerMiddleware(), bufferedRequestBodyMiddleware(1024, 2048, 100*time.Millisecond))
			router.POST("/aggregate/probe", func(c *gin.Context) {
				var document map[string]interface{}
				err := stdjson.NewDecoder(c.Request.Body).Decode(&document)
				if completeRequestBody(c, err) {
					t.Error("unvalidated tail reached operation")
					c.Status(200)
				}
			})
			srv := httptest.NewServer(router)
			defer srv.Close()
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			fmt.Fprint(conn, "POST /aggregate/probe HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n3\r\n{}\n\r\n")
			if tc.tail != "" {
				fmt.Fprintf(conn, "%x\r\n%s\r\n", len(tc.tail), tc.tail)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != tc.want {
				t.Fatalf("status=%d want=%d", response.StatusCode, tc.want)
			}
		})
	}
}

func TestParsedFormErrorResponses(t *testing.T) {
	for _, path := range []string{"/oauth/token", "/oauth/revoke", "/oauth/introspect", "/auth/signin"} {
		t.Run(path, func(t *testing.T) {
			router := gin.New()
			router.Use(requestBodyControllerMiddleware(), bufferedRequestBodyMiddleware(1024, 2048, time.Second))
			// Malformed input must return before touching the absent provider/resources.
			switch path {
			case "/oauth/token":
				router.POST(path, oauthTokenHandler(nil))
			case "/oauth/revoke":
				router.POST(path, oauthRevokeHandler(nil))
			case "/oauth/introspect":
				router.POST(path, oauthIntrospectHandler(nil))
			case "/auth/signin":
				router.POST(path, oauthSigninSubmitHandler(nil))
			}
			request := httptest.NewRequest("POST", path, strings.NewReader("client_id=bad%zz"))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response := newDeadlineRecorder()
			router.ServeHTTP(response, request)
			if response.Code != 400 {
				t.Fatalf("status=%d", response.Code)
			}
			if path == "/auth/signin" {
				if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") || !strings.Contains(response.Body.String(), "Invalid form submission.") {
					t.Fatalf("signin response=%s", response.Body.String())
				}
			} else {
				var body map[string]interface{}
				if err := stdjson.Unmarshal(response.Body.Bytes(), &body); err != nil || body["error"] != "invalid_request" {
					t.Fatalf("OAuth response=%s error=%v", response.Body.String(), err)
				}
			}
		})
	}
}
