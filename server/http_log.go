package server

import (
	"fmt"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"
)

// Browser WebSockets use the existing token query transport. Redact only the
// log representation: the original request still reaches normal authentication.
func httpLogFormatter(p gin.LogFormatterParams) string {
	path := p.Path
	if parsed, err := url.ParseRequestURI(path); err == nil {
		query := parsed.Query()
		for _, key := range []string{"token", "access_token", "refresh_token", "id_token", "code", "password"} {
			if query.Has(key) {
				query.Set(key, "[redacted]")
			}
		}
		parsed.RawQuery = query.Encode()
		path = parsed.String()
	} else {
		path = "[invalid request URI]"
	}
	return fmt.Sprintf("[GIN] %s | %3d | %13v | %15s | %-7s %q\n%s", p.TimeStamp.Format(time.DateTime), p.StatusCode, p.Latency, p.ClientIP, p.Method, path, p.ErrorMessage)
}
