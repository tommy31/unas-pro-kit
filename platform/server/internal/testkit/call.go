package testkit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// CSRFToken is the token the owner of the tests sends with a change.
const CSRFToken = "csrf-abc"

// Call sends one request to h as the owner, with a valid CSRF token unless
// headers say otherwise, and returns the status and the body.
func Call(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	all := map[string]string{"X-UserId": User, "X-UserRole": "owner", "X-Expected-Csrf-Token": CSRFToken, "X-Provided-Csrf-Token": CSRFToken}
	for key, value := range headers {
		all[key] = value
	}
	for key, value := range all {
		req.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, strings.TrimSpace(w.Body.String())
}
