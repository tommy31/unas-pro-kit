package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
)

const (
	apiPrefix    = "/api/v2/iscsi/"
	maxBodyBytes = 64 << 10
)

// requireUser refuses calls that did not pass the UniFi OS session check of nginx.
func requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-UserId") == "" {
			writeError(w, http.StatusForbidden, "ErrForbidden", "no authenticated user: call through the UniFi OS proxy")
			return
		}
		next.ServeHTTP(w, req)
	})
}

// requireRole refuses calls from a UniFi OS role that may not use the service:
// the LUNs, the hosts and the figures are not for every user of Drive.
func requireRole(roles []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if role := req.Header.Get("X-UserRole"); !slices.Contains(roles, role) {
			log.Printf("INFO refused %s %.80q: role %.40q may not read", req.Method, req.URL.Path, role)
			writeError(w, http.StatusForbidden, "ErrForbidden", fmt.Sprintf("role %.40q may not use the iSCSI and S3 screens", role))
			return
		}
		next.ServeHTTP(w, req)
	})
}

// notImplemented answers a call the service does not know with 501, in the
// error format of Drive. The journal keeps its method and path, never its body.
func notImplemented(w http.ResponseWriter, req *http.Request) {
	if !allowedMethod(req.Method) {
		writeError(w, http.StatusMethodNotAllowed, "ErrMethodNotAllowed", "method not allowed")
		return
	}
	log.Printf("INFO unknown call %s %.200q", req.Method, req.URL.Path)
	writeError(w, http.StatusNotImplemented, "ErrNotImplemented", "unas-kitd does not support this call")
}

// allowedMethod reports whether the Drive UI uses this method on the iSCSI API.
func allowedMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// readJSONBody returns the request body, which must be empty or valid JSON of
// at most maxBodyBytes. On failure it returns the HTTP status to answer.
func readJSONBody(w http.ResponseWriter, req *http.Request) (json.RawMessage, int, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("body larger than %d bytes", maxBodyBytes)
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

// writeError answers with the error envelope the Drive UI already reads.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload := map[string]map[string]string{"err": {"msg": msg, "code": code}}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("ERROR write response: %v", err)
	}
}

// internalError logs the cause and answers 500 without exposing it.
func internalError(w http.ResponseWriter, what string, err error) {
	log.Printf("ERROR %s: %v", what, err)
	writeError(w, http.StatusInternalServerError, "ErrInternal", "cannot "+what+", see the service journal")
}

// writeJSON answers with a JSON document.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("ERROR write response: %v", err)
	}
}

// refusal is a change the service declines, with the HTTP answer for the UI.
type refusal struct {
	status int
	code   string
	msg    string
}

// Error returns the message shown to the user.
func (r *refusal) Error() string { return r.msg }

// badRequest refuses a call whose content is not acceptable.
func badRequest(format string, args ...any) *refusal {
	return &refusal{http.StatusBadRequest, "ErrBadRequest", fmt.Sprintf(format, args...)}
}

// conflict refuses a call that the current state of LIO does not allow.
func conflict(format string, args ...any) *refusal {
	return &refusal{http.StatusConflict, "ErrConflict", fmt.Sprintf(format, args...)}
}

// notFound refuses a call on an object that does not exist.
func notFound(what string) *refusal {
	return &refusal{http.StatusNotFound, "ErrNotFound", "no " + what + " with this identifier"}
}

// decodeBody reads the JSON body of a change as a value of type T.
func decodeBody[T any](body json.RawMessage) (T, error) {
	var in T
	if err := json.Unmarshal(body, &in); err != nil {
		return in, badRequest("body: %v", err)
	}
	return in, nil
}

// respondError answers a refusal as it is, and any other failure as a 500.
func respondError(w http.ResponseWriter, req *http.Request, err error) {
	var refused *refusal
	if errors.As(err, &refused) {
		log.Printf("INFO refused %s %s: %s", req.Method, req.URL.Path, refused.msg)
		writeError(w, refused.status, refused.code, refused.msg)
		return
	}
	internalError(w, "apply the change", err)
}
