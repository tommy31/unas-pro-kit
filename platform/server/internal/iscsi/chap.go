package iscsi

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const chapRoute = web.APIPrefix + "ext/host-groups/{id}/chap"

var (
	chapUserPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,62}$`)
	// Twelve characters is the minimum of RFC 7143. Quotes, backslashes and
	// spaces are left out: initiator configuration files do not agree on them.
	chapSecretPattern = regexp.MustCompile(`^[A-Za-z0-9!#$%&()*+,./:;<=>?@^_{|}~-]{12,32}$`)
)

// chapJSON is the CHAP setting of one host group. The secret is never sent back.
type chapJSON struct {
	Enabled  bool   `json:"enabled"`
	Username string `json:"username"`
}

// chapRequest is the body of PATCH /ext/host-groups/{id}/chap.
type chapRequest struct {
	Enabled  bool   `json:"enabled"`
	Username string `json:"username"`
	Secret   string `json:"secret"`
}

// getCHAP answers GET /ext/host-groups/{id}/chap.
func (a api) getCHAP(w http.ResponseWriter, req *http.Request) {
	targets, err := a.lio.Targets()
	if err != nil {
		web.InternalError(w, "read targets", err)
		return
	}
	for _, t := range targets {
		if hostGroupID(t.IQN) == req.PathValue("id") {
			web.WriteJSON(w, http.StatusOK, chapJSON{Enabled: t.CHAP, Username: t.CHAPUser})
			return
		}
	}
	web.WriteError(w, http.StatusNotFound, "ErrNotFound", "no host group with this identifier")
}

// refuseSecret answers a CHAP change when the service is read-only, without reading its body.
func refuseSecret(w http.ResponseWriter, _ *http.Request) {
	web.WriteError(w, http.StatusNotImplemented, "ErrNotImplemented", "unas-kitd is read-only: CHAP cannot be changed")
}

// checkCHAP validates the credentials of a host group that will require CHAP.
// Its messages never repeat the secret.
func checkCHAP(in chapRequest) error {
	switch {
	case !chapUserPattern.MatchString(in.Username) || in.Username == lio.UnsetAuth:
		return web.BadRequest("CHAP user name: 1 to 63 letters, digits, '.', '_', ':', '@' or '-', starting with a letter or digit")
	case !chapSecretPattern.MatchString(in.Secret):
		return web.BadRequest("CHAP secret: 12 to 32 letters, digits or punctuation, without space, quote or backslash")
	}
	return nil
}

// setCHAP answers PATCH /ext/host-groups/{id}/chap: every host of the group
// must then log in with the given credentials, or with none when CHAP is
// switched off. Hosts that are connected stay connected until they log in again.
func (wr *writer) setCHAP(ctx context.Context, id string, body json.RawMessage) (any, error) {
	var in chapRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, web.BadRequest("body is not a CHAP setting")
	}
	params := map[string]any{"enabled": in.Enabled}
	if in.Enabled {
		if err := checkCHAP(in); err != nil {
			return nil, err
		}
		params["userid"], params["password"] = in.Username, in.Secret
	}
	state, err := wr.state()
	if err != nil {
		return nil, err
	}
	for _, t := range state.targets {
		if hostGroupID(t.IQN) != id {
			continue
		}
		params["iqn"] = t.IQN
		if err := wr.lio.Apply(ctx, "set_chap", params); err != nil {
			return nil, err
		}
		return wr.findCHAP(t.IQN)
	}
	return nil, web.NotFound("host group")
}

// findCHAP returns the CHAP setting the panel expects after a change.
func (wr *writer) findCHAP(iqn string) (any, error) {
	targets, err := wr.read.lio.Targets()
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		if t.IQN == iqn {
			return chapJSON{Enabled: t.CHAP, Username: t.CHAPUser}, nil
		}
	}
	return nil, web.NotFound("host group")
}
