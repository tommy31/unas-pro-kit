// Package unifi tells the owner of the NAS what goes wrong, through two
// internal APIs of UniFi OS: its Alarm Manager and its push relay.
package unifi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	alarmSource = "unas-kit"
	// alarmHome is the source the alarms are created under: the Alarm Manager
	// page of Drive lists the alarms of Drive only.
	alarmHome        = "drive"
	NotifyPath       = "/alarms/notify"
	TokenHeader      = "X-Unas-Kit-Alarm"
	alarmCallTimeout = 10 * time.Second
	alarmDeclareWait = 5 * time.Second
	alarmDeclareTry  = 6
	alarmPushApp     = "network"
	MarkerFile       = ".alarms-in-drive"

	BackupFailed   = "lun.backup.failed"
	SnapshotFailed = "lun.snapshot.failed"
	VolumeLow      = "lun.volume.low"
	VolumeFull     = "lun.volume.full"
	KitBroken      = "kit.broken"
)

// Triggers are what the kit tells the Alarm Manager of UniFi OS, in the
// order its page lists them.
var Triggers = []struct{ id, title string }{
	{BackupFailed, "LUN Backup Failed"},
	{SnapshotFailed, "Scheduled LUN Snapshot Failed"},
	{VolumeLow, "LUN Volume Almost Full"},
	{VolumeFull, "LUN Volume Full"},
	{KitBroken, "unas-pro-kit Needs Attention"},
}

// Notifier tells the owner of the NAS what goes wrong with the LUNs. The
// Alarm Manager of UniFi OS decides who is told, and calls back; the push
// itself goes through UniFi OS to the UniFi mobile app. These APIs are
// internal to UniFi OS: a failure is logged and never stops a change.
type Notifier struct {
	agent   string // API of the Alarm Manager
	core    string // API of UniFi OS that sends a push
	self    string // address the Alarm Manager calls back
	Token   string
	Marker  string // file that lists the triggers whose alarm was created
	client  *http.Client
	Pending sync.WaitGroup
}

// alarmEvent is one event, as the kit sends it and gets it back.
type alarmEvent struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

// alarmNotice is what the Alarm Manager sends when an alarm goes off.
type alarmNotice struct {
	Events    []alarmEvent `json:"events"`
	Receivers []struct {
		UserID string `json:"user_id"`
		Push   bool   `json:"push"`
	} `json:"receivers"`
}

// coreUser is a user of UniFi OS, with the account a push is sent to.
type coreUser struct {
	ID      string `json:"id"`
	SSOID   string `json:"sso_uuid"`
	IsOwner bool   `json:"isOwner"`
}

// NewNotifier returns the notifier of a service that listens on addr.
func NewNotifier(agent, core, addr, marker string) (*Notifier, error) {
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("token of the alarm callback: %w", err)
	}
	return &Notifier{
		agent: agent, core: core, self: "http://" + addr + NotifyPath, Token: hex.EncodeToString(secret),
		Marker: marker, client: &http.Client{Timeout: alarmCallTimeout},
	}, nil
}

// alarmCall is one request to UniFi OS: in is its JSON body, out takes the
// answer; both may be nil.
type alarmCall struct {
	method, url string
	in, out     any
}

// callAs sends one request in the name of a source of the Alarm Manager.
// UniFi OS refuses a read that has a body.
func (n *Notifier) callAs(ctx context.Context, source string, c alarmCall) error {
	method, url, in, out := c.method, c.url, c.in, c.out
	var sent io.Reader
	if in != nil {
		body, err := json.Marshal(in)
		if err != nil {
			return err
		}
		sent = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, sent)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Source", source)
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s answers HTTP %d: %.200s", method, url, resp.StatusCode, answer)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(answer, out)
}

// manifest describes the triggers of the kit and where an alarm calls back.
func (n *Notifier) manifest() map[string]any {
	triggers := []map[string]any{}
	for _, t := range Triggers {
		triggers = append(triggers, map[string]any{
			"id": t.id, "title": t.title, "required_scope_types": []string{}, "options_schema": nil,
			"event_schema": map[string]any{
				"type": "object", "required": []string{"id"}, "additionalProperties": true,
				"properties": map[string]any{"id": map[string]any{"type": "string", "const": t.id}},
			},
		})
	}
	return map[string]any{
		"trigger_categories": []map[string]any{{
			"id": "lun", "title": "iSCSI LUNs (unas-pro-kit)", "image": map[string]string{"type": "uic", "value": "ActivityIconL"}, "triggers": triggers,
		}},
		"action_categories": []any{},
		"notify_action": map[string]any{"handler": map[string]any{
			"type": "http", "method": http.MethodPost, "url": n.self,
			"headers": []map[string]string{{"name": TokenHeader, "value": n.Token}},
		}},
		"scope":  map[string]any{"type": "object", "properties": map[string]any{}},
		"config": map[string]any{"reset_url": "/proxy/drive" + web.DrivePrefix + "ext/alarms/reset"},
	}
}

// Declare gives the Alarm Manager the triggers of the kit and, once per
// trigger, an alarm that tells the owner. The alarms are created among those
// of Drive, whose Alarm Manager page then lists them; an alarm the owner
// deleted since is not created again, and a trigger a newer kit adds gets
// its alarm.
func (n *Notifier) Declare(ctx context.Context) error {
	if err := n.callAs(ctx, alarmSource, alarmCall{method: http.MethodPost, url: n.agent + "/api/v1/alarms/manifest", in: n.manifest(), out: nil}); err != nil {
		return err
	}
	raw, err := os.ReadFile(n.Marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	created := strings.Fields(string(raw))
	owner := ""
	for _, t := range Triggers {
		if slices.Contains(created, t.id) {
			continue
		}
		if owner == "" {
			if owner, err = n.owner(ctx); err != nil {
				return err
			}
		}
		alarm := map[string]any{
			"title":         t.title,
			"triggers_data": [][]map[string]any{{{"id": alarmSource + ":" + t.id}}},
			"actions_data":  [][]map[string]any{{{"id": alarmSource + ":notify", "data": map[string]any{"receivers": []string{owner}}}}},
		}
		if err := n.callAs(ctx, alarmHome, alarmCall{method: http.MethodPost, url: n.agent + "/api/v1/alarms", in: alarm}); err != nil {
			return err
		}
		created = append(created, t.id)
		if err := storage.ReplaceFile(n.Marker, []byte(strings.Join(created, "\n")+"\n")); err != nil {
			return err
		}
	}
	return nil
}

// owner returns the user of UniFi OS who owns the NAS.
func (n *Notifier) owner(ctx context.Context) (string, error) {
	var users []coreUser
	if err := n.callAs(ctx, alarmSource, alarmCall{method: http.MethodGet, url: n.core + "/api/users", in: nil, out: &users}); err != nil {
		return "", err
	}
	for _, u := range users {
		if u.IsOwner {
			return u.ID, nil
		}
	}
	return "", errors.New("UniFi OS names no owner to tell")
}

// Run declares the kit to the Alarm Manager, which may start after the
// service: it tries again with a growing wait, then gives up until the next
// start.
func (n *Notifier) Run(ctx context.Context) {
	wait := alarmDeclareWait
	for try := 1; ; try++ {
		err := n.Declare(ctx)
		if err == nil {
			slog.Info("alarms declared to UniFi OS", "source", alarmSource)
			return
		}
		if try == alarmDeclareTry {
			slog.Error("alarms not declared to UniFi OS: no notification until the next start", "tries", try, "err", err)
			return
		}
		slog.Warn("alarms not declared to UniFi OS, trying again", "try", try, "of", alarmDeclareTry, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			wait *= 2
		}
	}
}

// Raise tells the Alarm Manager an event, without making the caller wait. A
// service without notifier tells nothing.
func (n *Notifier) Raise(id, body string) {
	if n == nil {
		return
	}
	event := alarmEvent{ID: id, Body: body}
	for _, t := range Triggers {
		if t.id == id {
			event.Title = t.title
		}
	}
	n.Pending.Add(1)
	go func() {
		defer n.Pending.Done()
		ctx, cancel := context.WithTimeout(context.Background(), alarmCallTimeout)
		defer cancel()
		if err := n.callAs(ctx, alarmSource, alarmCall{method: http.MethodPost, url: n.agent + "/api/v1/alarms/events", in: []alarmEvent{event}, out: nil}); err != nil {
			slog.Warn("alarm not sent to UniFi OS", "alarm", id, "err", err)
		}
	}()
}

// Notify answers the call of the Alarm Manager when an alarm goes off: it
// sends each event as a push to the receivers who take pushes.
func (n *Notifier) Notify(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(req.Header.Get(TokenHeader)), []byte(n.Token)) != 1 {
		slog.Warn("alarm callback refused: missing or wrong token")
		web.WriteError(w, http.StatusForbidden, "ErrForbidden", "not the Alarm Manager of this NAS")
		return
	}
	var notice alarmNotice
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&notice); err != nil {
		web.WriteError(w, http.StatusBadRequest, "ErrBadRequest", "the notice is not JSON")
		return
	}
	to := []string{}
	for _, r := range notice.Receivers {
		if r.Push {
			to = append(to, r.UserID)
		}
	}
	for _, event := range notice.Events {
		if err := n.push(req.Context(), to, event); err != nil {
			web.InternalError(w, "send the push of an alarm", err)
			return
		}
	}
	web.WriteJSON(w, http.StatusOK, map[string]int{"pushed": len(to) * len(notice.Events)})
}

// push sends one event to the UniFi mobile app of these users of UniFi OS.
func (n *Notifier) push(ctx context.Context, userIDs []string, event alarmEvent) error {
	var users []coreUser
	if err := n.callAs(ctx, alarmSource, alarmCall{method: http.MethodGet, url: n.core + "/api/users", in: nil, out: &users}); err != nil {
		return err
	}
	accounts := []string{}
	for _, u := range users {
		if slices.Contains(userIDs, u.ID) && u.SSOID != "" {
			accounts = append(accounts, u.SSOID)
		}
	}
	if len(accounts) == 0 {
		return nil
	}
	message := map[string]any{"title": event.Title, "body": event.Body, "type": "notification", "sound": "default", "attributes": map[string]any{}}
	if err := n.callAs(ctx, alarmSource, alarmCall{method: http.MethodPost, url: n.core + "/api/cloud/notification", in: map[string]any{"ssoIds": accounts, "app": alarmPushApp, "message": message}, out: nil}); err != nil {
		return err
	}
	slog.Info("push sent to UniFi OS", "title", event.Title, "users", len(accounts))
	return nil
}
