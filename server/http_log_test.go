package server

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestHTTPLogsRedactBrowserCredentialsWithoutChangingAuthentication(t *testing.T) {
	var output bytes.Buffer
	router := gin.New()
	router.Use(gin.LoggerWithConfig(gin.LoggerConfig{Formatter: httpLogFormatter, Output: &output}))
	router.GET("/rtc/sessions/:id/signal", func(c *gin.Context) {
		if c.Query("token") != "private-token" {
			t.Error("log redaction changed auth input")
		}
		c.Status(204)
	})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest("GET", "/rtc/sessions/example/signal?token=private-token&token=second-secret&code=private-code&revision=2", nil))
	if response.Code != 204 {
		t.Fatal(response.Code)
	}
	for _, secret := range []string{"private-token", "second-secret", "private-code"} {
		if strings.Contains(output.String(), secret) {
			t.Fatalf("request credential logged: %s", secret)
		}
	}
	if !strings.Contains(output.String(), "revision=2") {
		t.Fatal("non-secret diagnostics lost")
	}
}
