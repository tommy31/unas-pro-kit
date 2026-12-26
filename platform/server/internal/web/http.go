// Package web holds what every HTTP route of unas-kitd shares: the checks of
// the caller, the JSON answers, and the refusals with their error codes.
package web

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
)

const (
	// DrivePrefix is the path of the iSCSI API of Drive, which the kit
	// serves in its place: nginx sends there what the Drive pages call, so
	// the routes of every subject of the kit start with it, S3 and backups included.
	DrivePrefix = "/api/v2/iscsi/"
	// MaxBodyBytes is the size a request body may not exceed.
	MaxBodyBytes = 64 << 10
)

// RequireUser refuses calls that did not pass the UniFi OS session check of nginx.
func RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-UserId") == "" {
			WriteError(w, http.StatusForbidden, "ErrForbidden", "no authenticated user: call through the UniFi OS proxy")
			return
		}
		next.ServeHTTP(w, req)
	})
}

// RequireRole refuses calls from a UniFi OS role that may not use the service:
// the LUNs, the hosts and the figures are not for every user of Drive.
func RequireRole(roles []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if role := req.Header.Get("X-UserRole"); !slices.Contains(roles, role) {
			slog.Info("refused: the role may not read", "method", req.Method, "path", Clip(req.URL.Path, 80), "role", Clip(role, 40))
			WriteError(w, http.StatusForbidden, "ErrForbidden", fmt.Sprintf("role %.40q may not use the iSCSI and S3 screens", role))
			return
		}
		next.ServeHTTP(w, req)
	})
}

// NotImplemented answers a call the service does not know with 501, in the
// error format of Drive. The journal keeps its method and path, never its body.
func NotImplemented(w http.ResponseWriter, req *http.Request) {
	if !allowedMethod(req.Method) {
		WriteError(w, http.StatusMethodNotAllowed, "ErrMethodNotAllowed", "method not allowed")
		return
	}
	slog.Info("unknown call", "method", req.Method, "path", Clip(req.URL.Path, 200))
	WriteError(w, http.StatusNotImplemented, "ErrNotImplemented", "unas-kitd does not support this call")
}

// allowedMethod reports whether the Drive UI uses this method on the iSCSI API.
func allowedMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// ReadJSONBody returns the request body, which must be empty or valid JSON of
// at most maxBodyBytes. On failure it returns the HTTP status to answer.
func ReadJSONBody(w http.ResponseWriter, req *http.Request) (json.RawMessage, int, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, MaxBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("body larger than %d bytes", MaxBodyBytes)
	}
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("read body: %w", err)
	}
	if len(body) == 0 {
		return nil, http.StatusOK, nil
	}
	if !json.Valid(body) {
		return nil, http.StatusBadRequest, errors.New("body is not valid JSON")
	}
	return body, http.StatusOK, nil
}

// WriteError answers with the error envelope the Drive UI already reads.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload := map[string]map[string]string{"err": {"msg": msg, "code": code}}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("write response", "err", err)
	}
}

// InternalError logs the cause and answers 500 without exposing it.
func InternalError(w http.ResponseWriter, what string, err error) {
	slog.Error("request failed", "what", what, "err", err)
	WriteError(w, http.StatusInternalServerError, "ErrInternal", "cannot "+what+", see the service journal")
}

// WriteJSON answers with a JSON document.
func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Error("write response", "err", err)
	}
}

// Refusal is a change the service declines, with the HTTP answer for the UI.
type Refusal struct {
	Status int
	Code   string
	Msg    string
}

// Error returns the message shown to the user.
func (r *Refusal) Error() string { return r.Msg }

// Refuse answers a call with an HTTP status, an error code that the caller
// can act on, and a message for a person.
func Refuse(status int, code, msg string) *Refusal {
	return &Refusal{Status: status, Code: code, Msg: msg}
}

// BadRequest refuses a call whose content is not acceptable.
func BadRequest(format string, args ...any) *Refusal {
	return Refuse(http.StatusBadRequest, "ErrBadRequest", fmt.Sprintf(format, args...))
}

// Conflict refuses a call that the current state of LIO does not allow.
func Conflict(format string, args ...any) *Refusal {
	return Refuse(http.StatusConflict, "ErrConflict", fmt.Sprintf(format, args...))
}

// NotFound refuses a call on an object that does not exist.
func NotFound(what string) *Refusal {
	return Refuse(http.StatusNotFound, "ErrNotFound", "no "+what+" with this identifier")
}

// DecodeBody reads the JSON body of a change as a value of type T.
func DecodeBody[T any](body json.RawMessage) (T, error) {
	var in T
	if err := json.Unmarshal(body, &in); err != nil {
		return in, BadRequest("body: %v", err)
	}
	return in, nil
}

// RespondError answers a refusal as it is, and any other failure as a 500.
func RespondError(w http.ResponseWriter, req *http.Request, err error) {
	var refused *Refusal
	if errors.As(err, &refused) {
		slog.Info("refused", "method", req.Method, "path", req.URL.Path, "reason", refused.Msg)
		WriteError(w, refused.Status, refused.Code, refused.Msg)
		return
	}
	InternalError(w, "apply the change", err)
}

// AuthorizeChange accepts a change only from one of the roles, with the CSRF token of its session.
func AuthorizeChange(req *http.Request, roles []string) error {
	role := req.Header.Get("X-UserRole")
	if !slices.Contains(roles, role) {
		return Refuse(http.StatusForbidden, "ErrForbidden", fmt.Sprintf("role %.40q may not change the iSCSI configuration", role))
	}
	expected, provided := req.Header.Get("X-Expected-Csrf-Token"), req.Header.Get("X-Provided-Csrf-Token")
	if expected == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) != 1 {
		slog.Warn("CSRF check failed", "method", req.Method, "path", req.URL.Path, "expectedSet", expected != "", "providedSet", provided != "")
		return Refuse(http.StatusForbidden, "ErrForbidden", "missing or wrong CSRF token: reload the page")
	}
	return nil
}

// Clip returns at most the first max characters of a value a caller sent,
// so that it cannot fill the journal.
func Clip(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}
