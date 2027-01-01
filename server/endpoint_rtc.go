package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/rtc"
	"github.com/gin-gonic/gin"
)

// RegisterRTCEndpoints uses the same auth middleware as the other protocol
// adapters. Refreshing it also enforces JWT expiry on an upgraded connection.
func RegisterRTCEndpoints(router *gin.Engine, current func() *rtc.Service, middleware *auth.AuthMiddleware) {
	for _, protocol := range []string{"whip", "whep"} {
		protocol := protocol
		endpoint := "/rtc/rooms/:reference_id/whip"
		if protocol == "whep" {
			endpoint = "/rtc/streams/:reference_id/whep"
		}
		for _, path := range []string{endpoint, "/rtc/" + protocol + "/:reference_id"} {
			session := path != endpoint
			handler := func(c *gin.Context) {
				service := current()
				if c.Request.Method != "OPTIONS" && (session || c.Request.Method != "GET") {
					table := "rtc_session"
					if !session {
						table = "rtc_room"
						if protocol == "whep" {
							table = "rtc_stream"
						}
					}
					if service.ProxyRTC(c.Writer, c.Request, table, c.Param("reference_id")) {
						return
					}
				}
				request := c.Request
				original, _ := request.Context().Value("user").(*auth.SessionUser)
				service.ServeBroadcast(c.Writer, request, protocol, c.Param("reference_id"), session, rtcAuthenticate(middleware, request, original))
			}
			for _, method := range []string{"GET", "OPTIONS", "POST", "PATCH", "DELETE"} {
				router.Handle(method, path, handler)
			}
		}
	}
	router.GET("/rtc/sessions/:reference_id/signal", func(c *gin.Context) {
		service := current()
		if service.ProxyRTC(c.Writer, c.Request, "rtc_session", c.Param("reference_id")) {
			return
		}
		request := c.Request
		original, _ := request.Context().Value("user").(*auth.SessionUser)
		service.Serve(c.Writer, request, c.Param("reference_id"), rtcAuthenticate(middleware, request, original))
	})
}

type rtcAuthResponse struct{ header http.Header }

func (w *rtcAuthResponse) Header() http.Header          { return w.header }
func (*rtcAuthResponse) Write(data []byte) (int, error) { return len(data), nil }
func (*rtcAuthResponse) WriteHeader(int)                {}

func rtcAuthenticate(middleware *auth.AuthMiddleware, request *http.Request, original *auth.SessionUser) func(context.Context) error {
	return func(ctx context.Context) error {
		writer := &rtcAuthResponse{header: make(http.Header)}
		ok, abort, refreshed := middleware.AuthCheckMiddlewareWithHttp(request.WithContext(ctx), writer, false)
		if !ok || abort || original == nil {
			return errors.New("RTC authentication expired")
		}
		user, _ := refreshed.Context().Value("user").(*auth.SessionUser)
		if user == nil || user.UserReferenceId != original.UserReferenceId {
			return errors.New("RTC authentication changed")
		}
		return nil
	}
}
