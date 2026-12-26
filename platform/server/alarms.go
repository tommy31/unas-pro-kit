package main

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
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	alarmSource = "unas-kit"
	// alarmHome is the source the alarms are created under: the Alarm Manager
	// page of Drive lists the alarms of Drive only.
	alarmHome        = "drive"
	alarmNotifyPath  = "/alarms/notify"
	alarmTokenHeader = "X-Unas-Kit-Alarm"
	alarmCallTimeout = 10 * time.Second
	alarmDeclareWait = 5 * time.Second
	alarmDeclareTry  = 6
	alarmPushApp     = "network"
	alarmsMarker     = ".alarms-in-drive"

	alarmBackupFailed   = "lun.backup.failed"
	alarmSnapshotFailed = "lun.snapshot.failed"
	alarmVolumeLow      = "lun.volume.low"
	alarmVolumeFull     = "lun.volume.full"
	alarmKitBroken      = "kit.broken"
)

// alarmTriggers are what the kit tells the Alarm Manager of UniFi OS, in the
// order its page lists them.
var alarmTriggers = []struct{ id, title string }{
	{alarmBackupFailed, "LUN Backup Failed"},
	{alarmSnapshotFailed, "Scheduled LUN Snapshot Failed"},
	{alarmVolumeLow, "LUN Volume Almost Full"},
	{alarmVolumeFull, "LUN Volume Full"},
	{alarmKitBroken, "unas-pro-kit Needs Attention"},
}

// notifier tells the owner of the NAS what goes wrong with the LUNs. The
// Alarm Manager of UniFi OS decides who is told, and calls back; the push
// itself goes through UniFi OS to the UniFi mobile app. These APIs are
// internal to UniFi OS: a failure is logged and never stops a change.
type notifier struct {
	agent   string // API of the Alarm Manager
	core    string // API of UniFi OS that sends a push
	self    string // address the Alarm Manager calls back
	token   string
	marker  string // file that lists the triggers whose alarm was created
	client  *http.Client
	pending sync.WaitGroup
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

// newNotifier returns the notifier of a service that listens on addr.
func newNotifier(agent, core, addr, marker string) (*notifier, error) {
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("token of the alarm callback: %w", err)
	}
	return &notifier{
		agent: agent, core: core, self: "http://" + addr + alarmNotifyPath, token: hex.EncodeToString(secret),
		marker: marker, client: &http.Client{Timeout: alarmCallTimeout},
	}, nil
}

// call sends one request as the kit: see callAs.
func (n *notifier) call(ctx context.Context, method, url string, in, out any) error {
	return n.callAs(ctx, alarmSource, alarmCall{method: method, url: url, in: in, out: out})
}

// alarmCall is one request to UniFi OS: in is its JSON body, out takes the
// answer; both may be nil.
type alarmCall struct {
	method, url string
	in, out     any
}

// callAs sends one request in the name of a source of the Alarm Manager.
// UniFi OS refuses a read that has a body.
func (n *notifier) callAs(ctx context.Context, source string, c alarmCall) error {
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
func (n *notifier) manifest() map[string]any {
	triggers := []map[string]any{}
	for _, t := range alarmTriggers {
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
			"headers": []map[string]string{{"name": alarmTokenHeader, "value": n.token}},
		}},
		"scope":  map[string]any{"type": "object", "properties": map[string]any{}},
		"config": map[string]any{"reset_url": "/proxy/drive" + apiPrefix + "ext/alarms/reset"},
	}
}

// declare gives the Alarm Manager the triggers of the kit and, once per
// trigger, an alarm that tells the owner. The alarms are created among those
// of Drive, whose Alarm Manager page then lists them; an alarm the owner
// deleted since is not created again, and a trigger a newer kit adds gets
// its alarm.
func (n *notifier) declare(ctx context.Context) error {
	if err := n.call(ctx, http.MethodPost, n.agent+"/api/v1/alarms/manifest", n.manifest(), nil); err != nil {
		return err
	}
	raw, err := os.ReadFile(n.marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	created := strings.Fields(string(raw))
	owner := ""
	for _, t := range alarmTriggers {
		if contains(created, t.id) {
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
		if err := os.WriteFile(n.marker, []byte(strings.Join(created, "\n")+"\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// owner returns the user of UniFi OS who owns the NAS.
func (n *notifier) owner(ctx context.Context) (string, error) {
	var users []coreUser
	if err := n.call(ctx, http.MethodGet, n.core+"/api/users", nil, &users); err != nil {
		return "", err
	}
	for _, u := range users {
		if u.IsOwner {
			return u.ID, nil
		}
	}
	return "", errors.New("UniFi OS names no owner to tell")
}

// run declares the kit to the Alarm Manager, which may start after the
// service: it tries again with a growing wait, then gives up until the next
// start.
func (n *notifier) run(ctx context.Context) {
	wait := alarmDeclareWait
	for try := 1; ; try++ {
		err := n.declare(ctx)
		if err == nil {
			log.Printf("INFO alarms declared to UniFi OS as %q", alarmSource)
			return
		}
		if try == alarmDeclareTry {
			log.Printf("ERROR alarms not declared to UniFi OS after %d tries, no notification until the next start: %v", try, err)
			return
		}
		log.Printf("WARNING alarms not declared to UniFi OS, try %d of %d: %v", try, alarmDeclareTry, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			wait *= 2
		}
	}
}

// raise tells the Alarm Manager an event, without making the caller wait. A
// service without notifier tells nothing.
func (n *notifier) raise(id, body string) {
	if n == nil {
		return
	}
	event := alarmEvent{ID: id, Body: body}
	for _, t := range alarmTriggers {
		if t.id == id {
			event.Title = t.title
		}
	}
	n.pending.Add(1)
	go func() {
		defer n.pending.Done()
		ctx, cancel := context.WithTimeout(context.Background(), alarmCallTimeout)
		defer cancel()
		if err := n.call(ctx, http.MethodPost, n.agent+"/api/v1/alarms/events", []alarmEvent{event}, nil); err != nil {
			log.Printf("WARNING alarm %s not sent to UniFi OS: %v", id, err)
		}
	}()
}

// notify answers the call of the Alarm Manager when an alarm goes off: it
// sends each event as a push to the receivers who take pushes.
func (n *notifier) notify(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(req.Header.Get(alarmTokenHeader)), []byte(n.token)) != 1 {
		log.Printf("WARNING alarm callback refused: missing or wrong token")
		writeError(w, http.StatusForbidden, "ErrForbidden", "not the Alarm Manager of this NAS")
		return
	}
	var notice alarmNotice
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&notice); err != nil {
		writeError(w, http.StatusBadRequest, "ErrBadRequest", "the notice is not JSON")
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
			internalError(w, "send the push of an alarm", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]int{"pushed": len(to) * len(notice.Events)})
}

// push sends one event to the UniFi mobile app of these users of UniFi OS.
func (n *notifier) push(ctx context.Context, userIDs []string, event alarmEvent) error {
	var users []coreUser
	if err := n.call(ctx, http.MethodGet, n.core+"/api/users", nil, &users); err != nil {
		return err
	}
	accounts := []string{}
	for _, u := range users {
		if contains(userIDs, u.ID) && u.SSOID != "" {
			accounts = append(accounts, u.SSOID)
		}
	}
	if len(accounts) == 0 {
		return nil
	}
	message := map[string]any{"title": event.Title, "body": event.Body, "type": "notification", "sound": "default", "attributes": map[string]any{}}
	if err := n.call(ctx, http.MethodPost, n.core+"/api/cloud/notification", map[string]any{"ssoIds": accounts, "app": alarmPushApp, "message": message}, nil); err != nil {
		return err
	}
	log.Printf("INFO push %q sent to %d user(s) of UniFi OS", event.Title, len(accounts))
	return nil
}

// watchSpace raises an alarm when the volume of the LUNs goes under a
// threshold of the reserve: once per change, not at every look.
func (wr *writer) watchSpace() {
	space, err := wr.space(wr.lunDir)
	if err != nil {
		log.Printf("ERROR free space of the LUN volume: %v", err)
		return
	}
	rank := map[string]int{spaceOK: 0, spaceLow: 1, spaceBlocked: 2}
	worse := rank[space.State] > rank[wr.spaceState]
	wr.spaceState = space.State
	if !worse {
		return
	}
	free := fmt.Sprintf("%.1f GB free of %.1f GB", float64(space.FreeBytes)/bytesPerGB, float64(space.TotalBytes)/bytesPerGB)
	if space.State == spaceBlocked {
		wr.alarms.raise(alarmVolumeFull, fmt.Sprintf("%s: snapshots and backups are refused under %d%% free.", free, space.BlockPercent))
		return
	}
	wr.alarms.raise(alarmVolumeLow, fmt.Sprintf("%s: snapshots and backups stop under %d%% free.", free, space.BlockPercent))
}
