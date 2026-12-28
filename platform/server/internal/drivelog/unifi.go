package drivelog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrChanged tells that Drive no longer describes the iSCSI events as the
// kit writes them: a row of the kit could then break its System Logs page.
var ErrChanged = errors.New("the iSCSI events of Drive are no longer as the kit writes them")

const (
	callTimeout = 10 * time.Second
	// source is the name the kit gives itself to UniFi OS.
	source = "unas-kit"
	// definitionsPath is where Drive tells its page how to show each event.
	definitionsPath = "/api/v2/systems/log-definitions"
)

// UniFi reads, on the loopback, two internal APIs: the users of UniFi OS,
// and what Drive says of the events of its System Logs.
type UniFi struct {
	// Core is the API of UniFi OS, Drive the API of Drive.
	Core, Drive string
}

// coreUser is a user of UniFi OS.
type coreUser struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
	IsOwner  bool   `json:"isOwner"`
}

// get reads one JSON document from a loopback API.
func get(ctx context.Context, url string, headers map[string]string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s answers HTTP %d: %.200s", url, resp.StatusCode, answer)
	}
	return json.Unmarshal(answer, out)
}

// users returns the users of UniFi OS.
func (u UniFi) users(ctx context.Context) ([]coreUser, error) {
	var users []coreUser
	err := get(ctx, u.Core+"/api/users", map[string]string{"X-Source": source}, &users)
	return users, err
}

// FullName returns the name UniFi OS shows for the user of this identifier.
func (u UniFi) FullName(ctx context.Context, id string) (string, error) {
	users, err := u.users(ctx)
	if err != nil {
		return "", err
	}
	for _, user := range users {
		if user.ID == id && user.FullName != "" {
			return user.FullName, nil
		}
	}
	return "", fmt.Errorf("UniFi OS names no user %.40q", id)
}

// Known checks that Drive shows each event of the kit with the sentence the
// kit fills. Drive answers its page for a user: the kit asks as the owner.
func (u UniFi) Known(ctx context.Context) error {
	users, err := u.users(ctx)
	if err != nil {
		return err
	}
	owner := ""
	for _, user := range users {
		if user.IsOwner {
			owner = user.ID
		}
	}
	if owner == "" {
		return errors.New("UniFi OS names no owner to ask Drive as")
	}
	var said struct {
		Events map[string]struct {
			Description string `json:"description"`
		} `json:"events"`
	}
	headers := map[string]string{"X-UserId": owner, "X-Username": source, "X-UserRole": "owner"}
	if err := get(ctx, u.Drive+definitionsPath, headers, &said); err != nil {
		return err
	}
	for _, k := range kinds {
		if said.Events[k.name].Description != k.text {
			return fmt.Errorf("%w: %s reads %q", ErrChanged, k.name, said.Events[k.name].Description)
		}
	}
	return nil
}
