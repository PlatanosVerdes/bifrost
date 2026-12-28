package access

import (
	"fmt"
	"log"
	"net/http"
	"strings"
)

func auditf(email, format string, args ...any) {
	log.Printf("[audit] %s %s", strings.ToLower(email), fmt.Sprintf(format, args...))
}

// Audited logs who made a change to a channel, once it has gone through.
func (a *Access) Audited(action string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next(rec, r)
		if rec.status >= http.StatusBadRequest {
			return
		}
		who := "someone not signed in"
		if a.provider != nil {
			if v, err := a.provider.viewer(r); err == nil && v.email != "" {
				who = v.email
			}
		}
		// Quoted: a path can carry an escaped line break, and with it a forged log line.
		target := fmt.Sprintf("%q", r.PathValue("slug"))
		if id := r.PathValue("id"); id != "" {
			target += fmt.Sprintf(" source %q", id)
		}
		auditf(who, "%s on %s", action, target)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
