package jmapserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCORS(t *testing.T) {
	defer testSetup(t)()

	handler := CORS(NewServer(100*1024, "/jmap/", false))

	do := func(method, path string, auth bool, hdr map[string]string) *http.Response {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Host = "mox.example"
		r.Header.Set("Origin", "https://webmail.example")
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		if auth {
			r.SetBasicAuth(testLoginAddress, password)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result()
	}

	// Preflight requests come without credentials, and are answered without
	// authentication.
	resp := do("OPTIONS", "/api/", false, map[string]string{"Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "authorization, content-type"})
	tcompare(t, resp.StatusCode, http.StatusNoContent)
	tcompare(t, resp.Header.Get("Access-Control-Allow-Origin"), "*")
	tcompare(t, resp.Header.Get("Access-Control-Allow-Methods"), "GET, HEAD, POST")
	tcompare(t, resp.Header.Get("Access-Control-Allow-Headers"), "Authorization, Content-Type, Last-Event-ID")
	// Never with credentials.
	tcompare(t, resp.Header.Get("Access-Control-Allow-Credentials"), "")

	// Errors are readable by web clients too.
	resp = do("GET", "/", false, nil)
	tcompare(t, resp.StatusCode, http.StatusUnauthorized)
	tcompare(t, resp.Header.Get("Access-Control-Allow-Origin"), "*")

	resp = do("GET", "/", true, nil)
	tcompare(t, resp.StatusCode, http.StatusOK)
	tcompare(t, resp.Header.Get("Access-Control-Allow-Origin"), "*")
	tcompare(t, resp.Header.Get("Access-Control-Expose-Headers"), "Content-Disposition, Retry-After")

	// An OPTIONS request that is not a preflight is handled by the server.
	resp = do("OPTIONS", "/", true, nil)
	tcompare(t, resp.StatusCode, http.StatusMethodNotAllowed)
}
