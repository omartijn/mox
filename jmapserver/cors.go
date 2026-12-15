package jmapserver

import (
	"net/http"
)

// CORS wraps a handler for JMAP endpoints, adding headers that allow web
// clients on other origins to use JMAP, and answering CORS preflight requests,
// which come without credentials.
//
// Any origin is allowed, but without credentials: browsers don't send cookies
// or cached HTTP basic authentication credentials with cross-origin requests,
// and don't make responses to such requests available to scripts. A web client
// must send the Authorization header itself. Requests to the API endpoint must
// have content-type application/json, so they always need a preflight, and
// cross-origin requests with cached credentials are never sent.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		if r.Method == "OPTIONS" && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST")
			// Last-Event-ID is for resuming event source connections.
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
			h.Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.Set("Access-Control-Expose-Headers", "Content-Disposition, Retry-After")
		next.ServeHTTP(w, r)
	})
}
