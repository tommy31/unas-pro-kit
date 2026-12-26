package hostgroup

import (
	"context"
	"regexp"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

var (
	chapUserPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,62}$`)
	// Twelve characters is the minimum of RFC 7143. Quotes, backslashes and
	// spaces are left out: initiator configuration files do not agree on them.
	chapSecretPattern = regexp.MustCompile(`^[A-Za-z0-9!#$%&()*+,./:;<=>?@^_{|}~-]{12,32}$`)
)

// CHAP is the CHAP setting of one host group. The secret is never sent back.
type CHAP struct {
	Enabled  bool   `json:"enabled"`
	Username string `json:"username"`
}

// CHAPRequest is the body of PATCH /ext/host-groups/{id}/chap.
type CHAPRequest struct {
	Enabled  bool   `json:"enabled"`
	Username string `json:"username"`
	Secret   string `json:"secret"`
}

// checkCHAP validates the credentials of a host group that will require CHAP.
// Its messages never repeat the secret.
func checkCHAP(in CHAPRequest) error {
	switch {
	case !chapUserPattern.MatchString(in.Username) || in.Username == lio.UnsetAuth:
		return web.BadRequest("CHAP user name: 1 to 63 letters, digits, '.', '_', ':', '@' or '-', starting with a letter or digit")
	case !chapSecretPattern.MatchString(in.Secret):
		return web.BadRequest("CHAP secret: 12 to 32 letters, digits or punctuation, without space, quote or backslash")
	}
	return nil
}

// CHAPOf returns the CHAP setting of one host group.
func (s *Service) CHAPOf(id string) (CHAP, error) {
	targets, err := s.LIO.Targets()
	if err != nil {
		return CHAP{}, err
	}
	for _, t := range targets {
		if ID(t.IQN) == id {
			return CHAP{Enabled: t.CHAP, Username: t.CHAPUser}, nil
		}
	}
	return CHAP{}, web.NotFound("host group")
}

// SetCHAP makes every host of the group log in with the given credentials,
// or with none when CHAP is switched off. Hosts that are connected stay
// connected until they log in again.
func (s *Service) SetCHAP(ctx context.Context, id string, in CHAPRequest) (CHAP, error) {
	params := map[string]any{"enabled": in.Enabled}
	if in.Enabled {
		if err := checkCHAP(in); err != nil {
			return CHAP{}, err
		}
		params["userid"], params["password"] = in.Username, in.Secret
	}
	state, err := s.LIO.State()
	if err != nil {
		return CHAP{}, err
	}
	for _, t := range state.Targets {
		if ID(t.IQN) != id {
			continue
		}
		params["iqn"] = t.IQN
		if err := s.LIO.Apply(ctx, "set_chap", params); err != nil {
			return CHAP{}, err
		}
		return s.CHAPOf(id)
	}
	return CHAP{}, web.NotFound("host group")
}
