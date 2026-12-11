package admin

import (
	"context"
	"net/http"
)

type remoteKey struct{}

type remoteInfo struct{ allowStatic bool }

func remoteFrom(r *http.Request) (remoteInfo, bool) {
	ri, ok := r.Context().Value(remoteKey{}).(remoteInfo)
	return ri, ok
}

// RemoteHandler serves the same routes as ServeHTTP for the remote listener.
// The Host must match the operator allowlist (a loopback Host never does, since
// that would defeat the rebinding check), static admin tokens get the ordinary
// 401 unless allowStatic is set, and the in-process panel session path cannot
// be reached. The panel itself is never mounted here.
func (s *Server) RemoteHandler(allowed func(host string) bool, allowStatic bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if allowed == nil || validLoopbackHost(r.Host) || !allowed(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden host"})
			return
		}
		ctx := context.WithValue(r.Context(), remoteKey{}, remoteInfo{allowStatic: allowStatic})
		// Shadow the session key so no caller-supplied context can authenticate by id.
		ctx = context.WithValue(ctx, sessionTokenKey{}, nil)
		s.mux.ServeHTTP(w, r.WithContext(ctx))
	})
}
