package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/gin-gonic/gin"
)

const (
	defaultBufferedRequestBodyLimit = 10 * 1024 * 1024
	maxBufferedRequestBodyLimit     = 16 * 1024 * 1024
	// A draft sends Base64 attachments plus JSON-escaped text/HTML. Its wire
	// budget is separate from the decoded and serialized MIME limits.
	maxMailDraftRequestBodyLimit  = 48 * 1024 * 1024
	defaultBufferedRequestTimeout = 30 * time.Second
	requestBodyControllerKey      = "daptin.requestBodyController"
	requestBodyFinishKey          = "daptin.requestBodyFinish"
)

func parseBufferedRequestTimeout(value string) (time.Duration, error) {
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 || seconds > int64((1<<63-1)/time.Second) {
		return 0, fmt.Errorf("http.buffered_request_timeout_seconds must be a positive integer duration in seconds")
	}
	return time.Duration(seconds) * time.Second, nil
}

// Capture the transport writer before compression/capture wrappers are installed.
// Some wrappers do not expose Unwrap, which ResponseController needs for deadlines.
func requestBodyControllerMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil && c.Request.Body != http.NoBody {
			c.Set(requestBodyControllerKey, http.NewResponseController(c.Writer))
		}
		c.Next()
	}
}

func closeRejectedBodyConnection(c *gin.Context) {
	// HTTP/2 rejection is stream-local. Connection: close would send GOAWAY
	// and evict unrelated streams from the multiplexed connection.
	if c.Request.ProtoMajor == 1 {
		c.Header("Connection", "close")
	}
}

// beginRequestBodyRead applies transport bounds without allocating a replay
// buffer. finish must run before database work; it checks any unread tail too.
func beginRequestBodyRead(c *gin.Context, limit int, timeout time.Duration) (func(error) int, int) {
	if c.Request.Body == nil || c.Request.Body == http.NoBody {
		return requestBodyErrorStatus, 0
	}
	if c.Request.ContentLength > int64(limit) {
		closeRejectedBodyConnection(c)
		return nil, http.StatusRequestEntityTooLarge
	}
	value, _ := c.Get(requestBodyControllerKey)
	controller, ok := value.(*http.ResponseController)
	if !ok || controller.SetReadDeadline(time.Now().Add(timeout)) != nil {
		closeRejectedBodyConnection(c)
		return nil, http.StatusInternalServerError
	}
	body := http.MaxBytesReader(c.Writer, c.Request.Body, int64(limit))
	c.Request.Body = body
	finished, status := false, 0
	return func(parseErr error) int {
		if finished {
			return status
		}
		finished = true
		if parseErr == nil {
			// Most parsers already consumed EOF. Probe before borrowing io.Copy's
			// scratch buffer; only an actual unread tail needs draining.
			var probe [1]byte
			_, parseErr = body.Read(probe[:])
			if parseErr == io.EOF {
				parseErr = nil
			} else if parseErr == nil {
				_, parseErr = io.Copy(io.Discard, body)
			}
		}
		status = requestBodyErrorStatus(parseErr)
		if status == 0 {
			if err := controller.SetReadDeadline(time.Time{}); err != nil {
				status = http.StatusInternalServerError
			}
		}
		if status != 0 {
			// Stop unread-body draining while closing a rejected transport body.
			_ = controller.SetReadDeadline(time.Now())
			closeRejectedBodyConnection(c)
		}
		_ = body.Close()
		return status
	}, 0
}

func requestBodyErrorStatus(err error) int {
	if err == nil {
		return 0
	}
	var oversized *http.MaxBytesError
	if errors.As(err, &oversized) {
		return http.StatusRequestEntityTooLarge
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || os.IsTimeout(err) {
		return http.StatusRequestTimeout
	}
	return http.StatusBadRequest
}

func finishRequestBody(c *gin.Context, parseErr error) int {
	value, _ := c.Get(requestBodyFinishKey)
	finish, ok := value.(func(error) int)
	if !ok {
		return http.StatusInternalServerError
	}
	return finish(parseErr)
}

func completeRequestBody(c *gin.Context, parseErr error) bool {
	if status := finishRequestBody(c, parseErr); status != 0 {
		c.AbortWithStatus(status)
		return false
	}
	return true
}

func requestForm(c *gin.Context) (url.Values, error) {
	if err := c.Request.ParseForm(); err != nil {
		return nil, err
	}
	if _, err := c.MultipartForm(); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, err
	}
	return c.Request.PostForm, nil
}

func readTimedRequestBody(c *gin.Context, limit int, timeout time.Duration) ([]byte, int) {
	if c.Request.Body == nil || c.Request.Body == http.NoBody {
		return nil, 0
	}
	finish, status := beginRequestBodyRead(c, limit, timeout)
	if status != 0 {
		return nil, status
	}
	var body []byte
	var err error
	if c.Request.Body != nil {
		body, err = io.ReadAll(c.Request.Body)
	}
	if status = finish(err); status != 0 {
		return nil, status
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	return body, 0
}

func parseBufferedRequestBodyLimit(value string) (int, error) {
	return parseRequestBodyLimit(value, "http.max_buffered_request_bytes", maxBufferedRequestBodyLimit)
}

func parseRequestBodyLimit(value, setting string, maximum int) (int, error) {
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 || limit > maximum {
		return 0, fmt.Errorf("%s must be an integer from 1 to %d", setting, maximum)
	}
	return limit, nil
}

func bufferedRequestPath(method, path string) bool {
	switch {
	case strings.HasPrefix(path, "/action/"):
		return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete || method == http.MethodGet
	case strings.HasPrefix(path, "/api/"):
		return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete
	case strings.HasPrefix(path, "/integration/"):
		return method == http.MethodPost
	case strings.HasPrefix(path, "/track/start/"):
		return method == http.MethodPost
	}
	return false
}

func handlerParsesRequestBody(c *gin.Context) bool {
	method, path := c.Request.Method, c.Request.URL.Path
	switch {
	case path == "/oauth/token", path == "/oauth/revoke", path == "/oauth/introspect", path == "/auth/signin":
		return method == http.MethodPost
	case strings.HasPrefix(path, "/aggregate/"):
		return method == http.MethodPost
	case strings.HasPrefix(path, "/_config/"):
		return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch
	case strings.HasPrefix(path, "/asset/") && strings.HasSuffix(path, "/upload"):
		return method == http.MethodPost && c.Query("operation") == "complete"
	}
	return false
}

func bufferedRequestBodyMiddleware(limit, mailDraftLimit int, timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if handlerParsesRequestBody(c) {
			finish, status := beginRequestBodyRead(c, limit, timeout)
			if status != 0 {
				c.AbortWithStatus(status)
				return
			}
			c.Set(requestBodyFinishKey, finish)
			// An early authorization denial need not consume the client's body.
			defer func() { finish(io.ErrUnexpectedEOF) }()
		} else if bufferedRequestPath(c.Request.Method, c.Request.URL.Path) {
			requestLimit := limit
			if c.Request.Method == http.MethodPost && c.Request.URL.Path == "/action/mail_account/draft_save" {
				user, _ := c.Request.Context().Value("user").(*auth.SessionUser)
				if user != nil && user.UserId > 0 && user.UserReferenceId != daptinid.NullReferenceId {
					requestLimit = mailDraftLimit
				}
			}
			_, status := readTimedRequestBody(c, requestLimit, timeout)
			if status != 0 {
				c.AbortWithStatus(status)
				return
			}
		}
		c.Next()
	}
}
