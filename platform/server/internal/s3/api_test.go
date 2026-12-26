package s3_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// The key pair the fake S3 server accepts. It is made up for the tests.
const (
	testKeyID  = "TESTKEYID00000000001"
	testSecret = "0123456789abcdef0123456789abcdef01234567"
	otherKeyID = "TESTKEYID00000000002"
	s3Path     = "ext/s3/"
)

// fakeS3 answers the calls of the page the way rclone serve s3 answers them.
type fakeS3 struct {
	mu      sync.Mutex
	buckets map[string]map[string][]byte
	// folders names the buckets that hold a folder without any object: rclone refuses to delete them.
	folders map[string]bool
	calls   []string
}

type fakeEntry struct {
	Key          string
	LastModified string
	Size         int
}

type fakePrefix struct{ Prefix string }

type fakeListing struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool
	NextContinuationToken string `xml:",omitempty"`
	CommonPrefixes        []fakePrefix
	Contents              []fakeEntry
}

// s3Fail answers an error document of S3.
func s3Fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>refused</Message></Error>`, code)
}

// awsEscape encodes a name or a value of a query as AWS signature version 4
// expects: everything but letters, digits, '-', '_', '.' and '~'.
func awsEscape(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			out.WriteByte(c)
			continue
		}
		fmt.Fprintf(&out, "%%%02X", c)
	}
	return out.String()
}

// canonicalQuery writes a query as the signature takes it: encoded, sorted by name then by value.
func canonicalQuery(query url.Values) string {
	parts := []string{}
	for name, values := range query {
		for _, value := range values {
			parts = append(parts, awsEscape(name)+"="+awsEscape(value))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "&")
}

// keyedHash returns the HMAC-SHA256 of a text.
func keyedHash(key []byte, text string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return mac.Sum(nil)
}

// signed reports whether a call carries the AWS signature version 4 of the
// test key pair for exactly what arrived: its method, path, query, the
// headers it says it signed, and the hash of its content.
func signed(req *http.Request) bool {
	const scheme = "AWS4-HMAC-SHA256"
	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, scheme+" ") {
		return false
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, scheme+" "), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[name] = value
	}
	keyID, scope, _ := strings.Cut(fields["Credential"], "/")
	if keyID != testKeyID {
		return false
	}
	var headers strings.Builder
	for _, name := range strings.Split(fields["SignedHeaders"], ";") {
		value := req.Header.Get(name)
		switch {
		case name == "host":
			value = req.Host
		case name == "content-length" && value == "":
			value = strconv.FormatInt(req.ContentLength, 10)
		}
		headers.WriteString(name + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}
	canonical := strings.Join([]string{req.Method, req.URL.EscapedPath(), canonicalQuery(req.URL.Query()), headers.String(),
		fields["SignedHeaders"], req.Header.Get("X-Amz-Content-Sha256")}, "\n")
	digest := sha256.Sum256([]byte(canonical))
	toSign := scheme + "\n" + req.Header.Get("X-Amz-Date") + "\n" + scope + "\n" + hex.EncodeToString(digest[:])
	key := []byte("AWS4" + testSecret)
	for _, part := range strings.Split(scope, "/") {
		key = keyedHash(key, part)
	}
	return hex.EncodeToString(keyedHash(key, toSign)) == fields["Signature"]
}

// ServeHTTP routes one call to the service, a bucket or an object.
func (f *fakeS3) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.Method+" "+req.URL.RequestURI())
	if !signed(req) {
		s3Fail(w, http.StatusForbidden, "SignatureDoesNotMatch")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	switch {
	case bucket == "":
		f.listBuckets(w)
	case key == "":
		f.bucketCall(w, req, bucket)
	default:
		f.objectCall(w, req, bucket, key)
	}
}

// listBuckets answers ListBuckets, in no particular order.
func (f *fakeS3) listBuckets(w http.ResponseWriter) {
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Buckets>`)
	for name := range f.buckets {
		fmt.Fprintf(w, `<Bucket><Name>%s</Name><CreationDate>2026-12-24T10:00:00.000Z</CreationDate></Bucket>`, name)
	}
	fmt.Fprint(w, `</Buckets></ListAllMyBucketsResult>`)
}

// bucketCall answers CreateBucket, DeleteBucket and ListObjectsV2.
func (f *fakeS3) bucketCall(w http.ResponseWriter, req *http.Request, bucket string) {
	objects, found := f.buckets[bucket]
	switch {
	case req.Method == http.MethodPut && found:
		s3Fail(w, http.StatusConflict, "BucketAlreadyExists")
	case req.Method == http.MethodPut:
		f.buckets[bucket] = map[string][]byte{}
	case !found:
		s3Fail(w, http.StatusNotFound, "NoSuchBucket")
	case req.Method == http.MethodDelete && (len(objects) > 0 || f.folders[bucket]):
		s3Fail(w, http.StatusConflict, "BucketNotEmpty")
	case req.Method == http.MethodDelete:
		delete(f.buckets, bucket)
		w.WriteHeader(http.StatusNoContent)
	default:
		f.listObjects(w, req.URL.Query(), objects)
	}
}

// listObjects answers one page of ListObjectsV2. Like rclone, it repeats the folders on every page.
func (f *fakeS3) listObjects(w http.ResponseWriter, query url.Values, objects map[string][]byte) {
	prefix, delimiter, token := query.Get("prefix"), query.Get("delimiter"), query.Get("continuation-token")
	limit, err := strconv.Atoi(query.Get("max-keys"))
	if err != nil || query.Get("list-type") != "2" {
		s3Fail(w, http.StatusBadRequest, "InvalidArgument")
		return
	}
	page := fakeListing{}
	folders := map[string]bool{}
	for _, key := range sortedKeys(objects) {
		rest, inside := strings.CutPrefix(key, prefix)
		if !inside {
			continue
		}
		if cut := strings.Index(rest, "/"); delimiter == "/" && cut >= 0 {
			if folder := prefix + rest[:cut+1]; !folders[folder] {
				folders[folder] = true
				page.CommonPrefixes = append(page.CommonPrefixes, fakePrefix{folder})
			}
			continue
		}
		if key <= token {
			continue
		}
		if len(page.Contents) == limit {
			page.IsTruncated, page.NextContinuationToken = true, page.Contents[limit-1].Key
			continue
		}
		page.Contents = append(page.Contents, fakeEntry{Key: key, LastModified: "2026-12-24T11:00:00.000Z", Size: len(objects[key])})
	}
	if err := xml.NewEncoder(w).Encode(page); err != nil {
		panic(err)
	}
}

// sortedKeys returns the keys of a bucket in the order S3 lists them.
func sortedKeys(objects map[string][]byte) []string {
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// objectCall answers GetObject, PutObject and DeleteObject.
func (f *fakeS3) objectCall(w http.ResponseWriter, req *http.Request, bucket, key string) {
	objects, found := f.buckets[bucket]
	if !found {
		s3Fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	switch req.Method {
	case http.MethodPut:
		content, err := io.ReadAll(req.Body)
		if err != nil || int64(len(content)) != req.ContentLength {
			s3Fail(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		objects[key] = content
	case http.MethodDelete:
		delete(objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		content, found := objects[key]
		if !found {
			s3Fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Write(content)
	}
}

// sawCall reports whether the fake S3 server received a call that starts with the given text.
func (f *fakeS3) sawCall(start string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if strings.HasPrefix(call, start) {
			return true
		}
	}
	return false
}

// fill puts count objects of 3 bytes below a prefix of a bucket.
func (f *fakeS3) fill(bucket, prefix string, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.buckets[bucket] == nil {
		f.buckets[bucket] = map[string][]byte{}
	}
	for i := range count {
		f.buckets[bucket][fmt.Sprintf("%sobject-%05d", prefix, i)] = []byte("abc")
	}
}

// s3Bench is a service with the S3 page, in front of a fake S3 server set up as s3-install.sh sets up the real one.
type s3Bench struct {
	fake    *fakeS3
	cfg     s3.Config
	api     *httptest.Server
	journal *testkit.Journal
}

// writeFile writes one file of a test setup.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// csrfToken is the token of the session of the test user.
const csrfToken = "csrf-abc"

// startAPI serves the S3 page for the given setup behind the checks of the
// service; without roles nothing authorizes a change and there is no page.
func startAPI(t *testing.T, cfg s3.Config, roles []string) (*httptest.Server, *testkit.Journal) {
	t.Helper()
	logged := testkit.CaptureJournal(t)
	page := s3.API{Cfg: cfg}
	if roles != nil {
		page.Roles = roles
		page.Authorize = func(req *http.Request) error { return web.AuthorizeChange(req, roles) }
	}
	mux := http.NewServeMux()
	page.Routes(mux)
	srv := httptest.NewServer(web.RequireUser(web.RequireRole([]string{"owner"}, mux)))
	t.Cleanup(srv.Close)
	return srv, logged
}

// newS3Bench starts a fake S3 server with two buckets, and the service in front of it.
func newS3Bench(t *testing.T) s3Bench {
	t.Helper()
	fake := &fakeS3{folders: map[string]bool{}, buckets: map[string]map[string][]byte{
		"photos": {"2026/a.jpg": []byte("aaaa"), "2026/b c+d.jpg": []byte("bb"), "2026/raw/x.dng": []byte("xxxxxx"), "readme.txt": []byte("hello")},
		"backup": {},
	}}
	server := httptest.NewTLSServer(fake)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	writeFile(t, filepath.Join(dir, "settings.env"), fmt.Sprintf("POOL_UUID=%s\nS3_SHARE=S3\nS3_PORT=%d\nS3_HOSTS=127.0.0.1,nas.example.lan\n", testkit.Pool, port))
	writeFile(t, filepath.Join(dir, "tls.crt"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	writeFile(t, filepath.Join(dir, "auth.env"), fmt.Sprintf("RCLONE_AUTH_KEY='\"%s,%s\",\"%s,%s\"'\n", testKeyID, testSecret, otherKeyID, strings.Repeat("f", 40)))
	bench := s3Bench{fake: fake, cfg: s3.Config{Settings: filepath.Join(dir, "settings.env"), Dir: dir}}
	bench.api, bench.journal = startAPI(t, bench.cfg, []string{"owner"})
	return bench
}

// call sends one call of the page as the owner with a valid CSRF token, unless headers say otherwise.
func (b s3Bench) call(t *testing.T, method, path string, body io.Reader, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, b.api.URL+web.DrivePrefix+s3Path+path, body)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{"X-UserId": testkit.User, "X-UserRole": "owner", "X-Expected-Csrf-Token": csrfToken, "X-Provided-Csrf-Token": csrfToken}
	for name, value := range headers {
		all[name] = value
	}
	for name, value := range all {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, strings.TrimSpace(string(raw))
}

// expect sends a call and fails the test unless it answers the status and a body that holds every given text.
func (b s3Bench) expect(t *testing.T, method, path, body string, status int, texts ...string) string {
	t.Helper()
	resp, got := b.call(t, method, path, strings.NewReader(body), nil)
	if resp.StatusCode != status {
		t.Fatalf("%s %s: got %d %s, want %d", method, path, resp.StatusCode, got, status)
	}
	for _, text := range texts {
		if !strings.Contains(got, text) {
			t.Errorf("%s %s: answer %s does not hold %s", method, path, got, text)
		}
	}
	return got
}

func TestStatusSaysWhatTheServerIsDoing(t *testing.T) {
	b := newS3Bench(t)
	got := b.expect(t, http.MethodGet, "status", "", http.StatusOK,
		`"state":"running"`, `"share":"S3"`, `"folder":"buckets"`, `"keyIds":["`+testKeyID+`","`+otherKeyID+`"]`, `"maxUploadBytes":1073741824`, `"certificateExpires":"20`)
	port := strings.TrimPrefix(b.fakeURL(t), "127.0.0.1:")
	if !strings.Contains(got, `"endpoints":["https://127.0.0.1:`+port+`","https://nas.example.lan:`+port+`"]`) {
		t.Errorf("endpoints missing in %s", got)
	}
	if strings.Contains(got, testSecret) || strings.Contains(got, strings.Repeat("f", 40)) {
		t.Errorf("the status holds a secret: %s", got)
	}

	writeFile(t, filepath.Join(b.cfg.Dir, "auth.env"), fmt.Sprintf("RCLONE_AUTH_KEY='\"%s,%s\"'\n", testKeyID, strings.Repeat("0", 40)))
	b.expect(t, http.MethodGet, "status", "", http.StatusOK, `"state":"error"`, "does not answer as expected")
	b.expect(t, http.MethodGet, "buckets", "", http.StatusBadGateway, "ErrS3", "SignatureDoesNotMatch")

	writeFile(t, filepath.Join(b.cfg.Dir, "tls.crt"), "not a certificate")
	b.expect(t, http.MethodGet, "status", "", http.StatusOK, `"state":"error"`, `"certificateExpires":""`)
	b.expect(t, http.MethodGet, "buckets", "", http.StatusInternalServerError, "ErrInternal")
	writeFile(t, filepath.Join(b.cfg.Dir, "tls.crt"), "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")
	b.expect(t, http.MethodGet, "status", "", http.StatusOK, `"state":"error"`, `"certificateExpires":""`)

	if err := os.Rename(filepath.Join(b.cfg.Dir, "tls.crt"), filepath.Join(b.cfg.Dir, "tls.old")); err != nil {
		t.Fatal(err)
	}
	b.expect(t, http.MethodGet, "status", "", http.StatusOK, `"state":"not_installed"`, `"share":"S3"`, `"keyIds":[]`)
	b.expect(t, http.MethodGet, "buckets", "", http.StatusServiceUnavailable, "ErrS3NotInstalled")
	b.expect(t, http.MethodGet, "certificate", "", http.StatusServiceUnavailable, "ErrS3NotInstalled")

	writeFile(t, b.cfg.Settings, "S3_SHARE=S3\nS3_PORT=9000\nS3_HOSTS=bad host\n")
	b.expect(t, http.MethodGet, "status", "", http.StatusOK, `"state":"error"`, "malformed")
	b.expect(t, http.MethodGet, "buckets", "", http.StatusInternalServerError, "ErrInternal")
	writeFile(t, b.cfg.Settings, "POOL_UUID="+testkit.Pool+"\n")
	b.expect(t, http.MethodGet, "status", "", http.StatusOK, `"state":"not_configured"`, `"endpoints":[]`)
	b.expect(t, http.MethodPost, "buckets", `{"name":"new-bucket"}`, http.StatusServiceUnavailable, "ErrS3NotInstalled")
}

// fakeURL returns the address of the fake S3 server.
func (b s3Bench) fakeURL(t *testing.T) string {
	t.Helper()
	setup, err := b.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort("127.0.0.1", setup.Port)
}

func TestStatusSeesAStoppedServer(t *testing.T) {
	b := newS3Bench(t)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	writeFile(t, b.cfg.Settings, fmt.Sprintf("S3_SHARE=S3\nS3_PORT=%d\nS3_HOSTS=127.0.0.1\n", port))
	b.expect(t, http.MethodGet, "status", "", http.StatusOK, `"state":"stopped"`, "not running")
	b.expect(t, http.MethodGet, "buckets", "", http.StatusServiceUnavailable, "ErrS3Stopped")
	resp, got := b.call(t, http.MethodGet, "buckets/photos/object?key=readme.txt", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || testkit.ErrCode(t, got) != "ErrS3Stopped" {
		t.Errorf("download: got %d %s", resp.StatusCode, got)
	}
	resp, got = b.call(t, http.MethodPut, "buckets/photos/object?key=new.txt", strings.NewReader("data"), nil)
	if resp.StatusCode != http.StatusServiceUnavailable || testkit.ErrCode(t, got) != "ErrS3Stopped" {
		t.Errorf("upload: got %d %s", resp.StatusCode, got)
	}
}

func TestOnlyAnAllowedRoleUsesThePage(t *testing.T) {
	b := newS3Bench(t)
	reads := []string{"status", "certificate", "buckets", "buckets/photos/objects", "buckets/photos/usage", "buckets/photos/exists?key=readme.txt", "buckets/photos/object?key=readme.txt"}
	for _, path := range reads {
		for _, role := range []string{"viewer", ""} {
			resp, got := b.call(t, http.MethodGet, path, nil, map[string]string{"X-UserRole": role})
			if resp.StatusCode != http.StatusForbidden || testkit.ErrCode(t, got) != "ErrForbidden" {
				t.Errorf("GET %s as %q: got %d %s, want 403", path, role, resp.StatusCode, got)
			}
		}
		if resp, got := b.call(t, http.MethodGet, path, nil, map[string]string{"X-UserId": ""}); resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s without user: got %d %s, want 403", path, resp.StatusCode, got)
		}
	}
	changes := map[string]string{
		"buckets":                              http.MethodPost,
		"buckets/photos?expect=4":              http.MethodDelete,
		"buckets/photos/objects?prefix=2026/":  http.MethodDelete,
		"buckets/photos/object?key=readme.txt": http.MethodDelete,
		"buckets/photos/object?key=new.txt":    http.MethodPut,
	}
	for path, method := range changes {
		for _, headers := range []map[string]string{{"X-UserRole": "viewer"}, {"X-Provided-Csrf-Token": "wrong"}, {"X-Expected-Csrf-Token": "", "X-Provided-Csrf-Token": ""}} {
			resp, got := b.call(t, method, path, strings.NewReader(`{"name":"new-bucket"}`), headers)
			if resp.StatusCode != http.StatusForbidden || testkit.ErrCode(t, got) != "ErrForbidden" {
				t.Errorf("%s %s with %v: got %d %s, want 403", method, path, headers, resp.StatusCode, got)
			}
		}
	}
	if len(b.fake.calls) != 0 || b.journal.Applied() != 0 {
		t.Errorf("refused calls reached the S3 server %v or were logged as applied %q", b.fake.calls, b.journal.String())
	}
}

func TestAReadOnlyServiceHasNoS3Page(t *testing.T) {
	b := newS3Bench(t)
	b.api, _ = startAPI(t, b.cfg, nil)
	for _, path := range []string{"status", "buckets", "buckets/photos/object?key=readme.txt"} {
		resp, got := b.call(t, http.MethodGet, path, nil, nil)
		if resp.StatusCode != http.StatusNotImplemented || testkit.ErrCode(t, got) != "ErrNotImplemented" {
			t.Errorf("GET %s: got %d %s, want 501", path, resp.StatusCode, got)
		}
	}
}

func TestBucketsAreListedAndCreated(t *testing.T) {
	b := newS3Bench(t)
	b.expect(t, http.MethodGet, "buckets", "", http.StatusOK, `{"buckets":[{"name":"backup","created":"2026-12-24T10:00:00.000Z"},{"name":"photos",`)
	b.expect(t, http.MethodPost, "buckets", `{"name":"new-bucket"}`, http.StatusOK, `"name":"new-bucket"`)
	if _, found := b.fake.buckets["new-bucket"]; !found {
		t.Error("the bucket was not created")
	}
	if got := b.expect(t, http.MethodPost, "buckets", `{"name":"new-bucket"}`, http.StatusConflict); testkit.ErrCode(t, got) != "ErrConflict" {
		t.Errorf("existing bucket: %s", got)
	}
	for _, body := range []string{`{"name":"ab"}`, `{"name":"Upper"}`, `{"name":"with.dot"}`, `{"name":"-start"}`, `{"name":"end-"}`, `{"name":"a/b"}`, `{"name":"../etc"}`,
		`{"name":"` + strings.Repeat("a", 64) + `"}`, `{}`, `[]`, `{"name":7}`, `not json`} {
		if got := b.expect(t, http.MethodPost, "buckets", body, http.StatusBadRequest); testkit.ErrCode(t, got) != "ErrBadRequest" {
			t.Errorf("%s: %s", body, got)
		}
	}
	b.expect(t, http.MethodPost, "buckets", `{"name":"`+strings.Repeat("a", web.MaxBodyBytes)+`"}`, http.StatusRequestEntityTooLarge)
	if len(b.fake.buckets) != 3 {
		t.Errorf("a refused name reached the S3 server: %d buckets", len(b.fake.buckets))
	}
	// The journal names the one bucket creation that was applied, with its user, and never holds the secret.
	logged := b.journal.String()
	if b.journal.Applied() != 1 || !strings.Contains(logged, `buckets query="" user=`+testkit.User) || strings.Contains(logged, testSecret) {
		t.Errorf("journal: %s", logged)
	}
}

func TestObjectsAreListedByFolder(t *testing.T) {
	b := newS3Bench(t)
	b.expect(t, http.MethodGet, "buckets/photos/objects", "", http.StatusOK,
		`"bucket":"photos","prefix":"","folders":["2026/"],"objects":[{"key":"readme.txt","size":5,"modified":"2026-12-24T11:00:00.000Z"}],"next":""`)
	b.expect(t, http.MethodGet, "buckets/photos/objects?prefix="+url.QueryEscape("2026/"), "", http.StatusOK,
		`"folders":["2026/raw/"]`, `{"key":"2026/a.jpg","size":4,`, `{"key":"2026/b c+d.jpg","size":2,`)
	b.expect(t, http.MethodGet, "buckets/backup/objects", "", http.StatusOK, `"folders":[],"objects":[],"next":""`)
	if got := b.expect(t, http.MethodGet, "buckets/missing/objects", "", http.StatusNotFound); testkit.ErrCode(t, got) != "ErrNotFound" {
		t.Errorf("missing bucket: %s", got)
	}
	for _, prefix := range []string{"2026", "/2026/", "a//b/", "../", "a/../b/", "./", "a\x01/", `a\b/`, strings.Repeat("a", 1025) + "/"} {
		if got := b.expect(t, http.MethodGet, "buckets/photos/objects?prefix="+url.QueryEscape(prefix), "", http.StatusBadRequest); testkit.ErrCode(t, got) != "ErrBadRequest" {
			t.Errorf("prefix %q: %s", prefix, got)
		}
	}
}

func TestObjectsAreListedPageAfterPage(t *testing.T) {
	b := newS3Bench(t)
	b.fake.fill("backup", "", s3.ListPageKeys+5)
	b.fake.fill("backup", "sub/", 1)
	var first s3.ListingJSON
	decodeJSON(t, b.expect(t, http.MethodGet, "buckets/backup/objects", "", http.StatusOK), &first)
	if len(first.Objects) != s3.ListPageKeys || first.Next == "" || len(first.Folders) != 1 {
		t.Fatalf("first page: %d objects, next %q, folders %v", len(first.Objects), first.Next, first.Folders)
	}
	var second s3.ListingJSON
	decodeJSON(t, b.expect(t, http.MethodGet, "buckets/backup/objects?token="+url.QueryEscape(first.Next), "", http.StatusOK), &second)
	if len(second.Objects) != 5 || second.Next != "" || second.Objects[4].Key != fmt.Sprintf("object-%05d", s3.ListPageKeys+4) {
		t.Errorf("second page: %d objects, next %q", len(second.Objects), second.Next)
	}
	// rclone names the folders again on every page: the page of the browser shows each one once.
	if len(second.Folders) != 1 || second.Folders[0] != "sub/" {
		t.Errorf("second page: folders %v", second.Folders)
	}
}

func TestBucketNamesNeverLeaveTheSharedDrive(t *testing.T) {
	b := newS3Bench(t)
	for _, name := range []string{"%2e%2e", "%2e", "a%2Fb", "a%5Cb", "a%00b", strings.Repeat("a", 256)} {
		for _, call := range []string{"/objects", "/usage", "/exists?key=readme.txt", "/object?key=readme.txt"} {
			resp, got := b.call(t, http.MethodGet, "buckets/"+name+call, nil, nil)
			if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET buckets/%s%s: got %d %s", name, call, resp.StatusCode, got)
			}
		}
		resp, got := b.call(t, http.MethodDelete, "buckets/"+name+"?expect=0", nil, nil)
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
			t.Errorf("DELETE buckets/%s: got %d %s", name, resp.StatusCode, got)
		}
	}
	if len(b.fake.calls) != 0 {
		t.Errorf("a refused bucket name reached the S3 server: %v", b.fake.calls)
	}
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "a\nb", "a\x7fb", string([]byte{0xff, 0xfe})} {
		if s3.CheckBucket(name) == nil {
			t.Errorf("checkBucket accepts %q", name)
		}
	}
	for _, name := range []string{"photos", "My Folder", "été"} {
		if err := s3.CheckBucket(name); err != nil {
			t.Errorf("checkBucket refuses %q: %v", name, err)
		}
	}
}

func TestUsageCountsEveryObjectBelowAPrefix(t *testing.T) {
	b := newS3Bench(t)
	b.expect(t, http.MethodGet, "buckets/photos/usage", "", http.StatusOK, `{"objects":4,"bytes":17,"complete":true}`)
	b.expect(t, http.MethodGet, "buckets/photos/usage?prefix="+url.QueryEscape("2026/raw/"), "", http.StatusOK, `{"objects":1,"bytes":6,"complete":true}`)
	b.expect(t, http.MethodGet, "buckets/photos/usage?prefix=nofolder", "", http.StatusBadRequest)
	b.expect(t, http.MethodGet, "buckets/missing/usage", "", http.StatusNotFound)
	b.fake.fill("backup", "", 2*s3.ListPageKeys+5)
	b.expect(t, http.MethodGet, "buckets/backup/usage", "", http.StatusOK, fmt.Sprintf(`{"objects":%d,"bytes":%d,"complete":true}`, 2*s3.ListPageKeys+5, 3*(2*s3.ListPageKeys+5)))

	setup, err := b.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	client, err := s3.NewClient(setup)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	complete, err := client.Walk(context.Background(), s3.Place{Bucket: "backup", Prefix: ""}, 2, func(string, int64) bool { seen++; return true })
	if err != nil || complete || seen != 2*s3.ListPageKeys {
		t.Errorf("walk limited to 2 pages: complete %t, %d objects, %v", complete, seen, err)
	}
}

func TestThePageKnowsWhetherAnUploadWouldReplaceAnObject(t *testing.T) {
	b := newS3Bench(t)
	b.expect(t, http.MethodGet, "buckets/photos/exists?key="+url.QueryEscape("2026/b c+d.jpg"), "", http.StatusOK, `{"exists":true}`)
	b.expect(t, http.MethodGet, "buckets/photos/exists?key=2026%2Fnone.jpg", "", http.StatusOK, `{"exists":false}`)
	b.expect(t, http.MethodGet, "buckets/missing/exists?key=a", "", http.StatusOK, `{"exists":false}`)
	b.expect(t, http.MethodGet, "buckets/photos/exists?key=..%2Fa", "", http.StatusBadRequest, "ErrBadRequest")
	writeFile(t, filepath.Join(b.cfg.Dir, "auth.env"), fmt.Sprintf("RCLONE_AUTH_KEY='\"%s,%s\"'\n", testKeyID, strings.Repeat("0", 40)))
	b.expect(t, http.MethodGet, "buckets/photos/exists?key=readme.txt", "", http.StatusBadGateway, "ErrS3")
}

func TestAnObjectIsDeleted(t *testing.T) {
	b := newS3Bench(t)
	b.expect(t, http.MethodDelete, "buckets/photos/object?key="+url.QueryEscape("2026/b c+d.jpg"), "", http.StatusOK, `{"deleted":"2026/b c+d.jpg"}`)
	if _, found := b.fake.buckets["photos"]["2026/b c+d.jpg"]; found || len(b.fake.buckets["photos"]) != 3 {
		t.Errorf("objects left: %d", len(b.fake.buckets["photos"]))
	}
	for _, key := range []string{"", "/a", "a/", "a//b", "../a", "a/./b", "a\tb"} {
		b.expect(t, http.MethodDelete, "buckets/photos/object?key="+url.QueryEscape(key), "", http.StatusBadRequest, "ErrBadRequest")
	}
	b.expect(t, http.MethodDelete, "buckets/missing/object?key=a", "", http.StatusNotFound, "ErrNotFound")
	logged := b.journal.String()
	if !strings.Contains(logged, `buckets/photos/object query="key=`+url.QueryEscape("2026/b c+d.jpg")+`" user=`+testkit.User) {
		t.Errorf("journal: %s", logged)
	}
}

func TestAFolderIsDeletedOnlyWithTheCountTheUserSaw(t *testing.T) {
	b := newS3Bench(t)
	folder := "buckets/photos/objects?prefix=" + url.QueryEscape("2026/")
	b.expect(t, http.MethodDelete, folder+"&expect=2", "", http.StatusConflict, "there are now 3 objects, not 2")
	b.expect(t, http.MethodDelete, folder, "", http.StatusBadRequest, "expect")
	b.expect(t, http.MethodDelete, folder+"&expect=-1", "", http.StatusBadRequest, "expect")
	b.expect(t, http.MethodDelete, "buckets/photos/objects?expect=4", "", http.StatusBadRequest, "prefix")
	b.expect(t, http.MethodDelete, "buckets/photos/objects?prefix=2026&expect=3", "", http.StatusBadRequest, "ends with")
	if len(b.fake.buckets["photos"]) != 4 {
		t.Fatalf("a refused deletion removed objects: %d left", len(b.fake.buckets["photos"]))
	}
	b.expect(t, http.MethodDelete, folder+"&expect=3", "", http.StatusOK, `{"deleted":3}`)
	if len(b.fake.buckets["photos"]) != 1 {
		t.Errorf("objects left: %d", len(b.fake.buckets["photos"]))
	}
	b.fake.fill("backup", "many/", s3.MaxPurgeKeys+1)
	b.expect(t, http.MethodDelete, fmt.Sprintf("buckets/backup/objects?prefix=many/&expect=%d", s3.MaxPurgeKeys+1), "", http.StatusConflict, "more than 1000 objects")
	if len(b.fake.buckets["backup"]) != s3.MaxPurgeKeys+1 {
		t.Errorf("a refused deletion removed objects: %d left", len(b.fake.buckets["backup"]))
	}
}

func TestABucketIsDeletedWithItsObjects(t *testing.T) {
	b := newS3Bench(t)
	b.expect(t, http.MethodDelete, "buckets/photos?expect=3", "", http.StatusConflict, "there are now 4 objects")
	b.expect(t, http.MethodDelete, "buckets/photos", "", http.StatusBadRequest, "expect")
	b.expect(t, http.MethodDelete, "buckets/photos?expect=4", "", http.StatusOK, `{"deleted":4}`)
	if _, found := b.fake.buckets["photos"]; found {
		t.Error("the bucket is still there")
	}
	b.expect(t, http.MethodDelete, "buckets/photos?expect=0", "", http.StatusNotFound, "ErrNotFound")
	b.fake.folders["backup"] = true
	b.expect(t, http.MethodDelete, "buckets/backup?expect=0", "", http.StatusConflict, "folders without any object")
	if _, found := b.fake.buckets["backup"]; !found {
		t.Error("the bucket that could not be deleted is gone")
	}
	if !strings.Contains(b.journal.String(), `buckets/photos query="expect=4" user=`+testkit.User) {
		t.Errorf("journal: %s", b.journal.String())
	}
}

func TestTheCertificateIsDownloaded(t *testing.T) {
	b := newS3Bench(t)
	resp, got := b.call(t, http.MethodGet, "certificate", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(got, "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("got %d %.60s", resp.StatusCode, got)
	}
	if resp.Header.Get("Content-Disposition") != `attachment; filename="unas-s3.crt"` {
		t.Errorf("headers: %v", resp.Header)
	}
}

// decodeJSON reads an answer of the page.
func decodeJSON(t *testing.T, raw string, out any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		t.Fatalf("decode %.200s: %v", raw, err)
	}
}
