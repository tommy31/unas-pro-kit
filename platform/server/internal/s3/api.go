// Package s3 serves the S3 page of Drive: the buckets and the objects of the
// rclone S3 endpoint of the NAS, read and changed through signed requests.
package s3

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// The API of the S3 page of the Drive interface. It is a client of the S3 server that
// s3-install.sh sets up (rclone serve s3), reached on the loopback with one of
// its key pairs: unas-kitd never touches the files of the shared drive, so it
// needs no right on them, and what the page creates is created by rclone, like
// what any S3 client creates.
const (
	s3Route = web.APIPrefix + "ext/s3/"

	// A bucket is measured for this long at most; the page then says that there is more.
	s3UsageBudget  = 5 * time.Second
	s3PurgeTimeout = 60 * time.Second

	maxKeyBytes = 1024
	// A bucket is measured over at most this many pages of listPageKeys objects.
	maxUsagePages = 50
	// The page deletes at most this many objects in one call.
	MaxPurgeKeys = 1000
)

// What rclone accepts when it creates a bucket.
var bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

// API serves the S3 page. wr gives the roles allowed to use it and the CSRF
// check; it is nil when the service is read-only.
type API struct {
	Cfg Config
	// Roles are the UniFi OS roles that may use the page. authorize accepts a
	// change of the page; without it the service is read-only and has no page.
	Roles     []string
	Authorize func(req *http.Request) error
}

// s3Call is one operation of the page on the S3 server: it returns the document to answer.
type s3Call func(ctx context.Context, c *s3Client, req *http.Request, body json.RawMessage) (any, error)

// s3BucketsFolder is the folder at the root of the shared drive that the S3
// server serves: its folders are the buckets, and nothing above it is reachable
// through S3. unas-s3.service serves the folder of the same name; the page
// takes the name from the status, never from a copy of its own.
const s3BucketsFolder = "buckets"

// s3StatusJSON tells the page what it can do, and the user how to connect a client.
type s3StatusJSON struct {
	State              string   `json:"state"`
	Detail             string   `json:"detail"`
	Share              string   `json:"share"`
	Folder             string   `json:"folder"`
	Endpoints          []string `json:"endpoints"`
	KeyIDs             []string `json:"keyIds"`
	CertificateExpires string   `json:"certificateExpires"`
	MaxUploadBytes     int64    `json:"maxUploadBytes"`
}

// bucketJSON is one bucket: a folder of the buckets folder of the shared drive.
type bucketJSON struct {
	Name    string `json:"name"`
	Created string `json:"created"`
}

// objectJSON is one object of a listing.
type objectJSON struct {
	Key      string `json:"key"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

// ListingJSON is one page of the content of a bucket below a prefix.
type ListingJSON struct {
	Bucket  string       `json:"bucket"`
	Prefix  string       `json:"prefix"`
	Folders []string     `json:"folders"`
	Objects []objectJSON `json:"objects"`
	Next    string       `json:"next"`
}

// s3UsageJSON is the number and the size of the objects below a prefix.
// Complete is false when there were too many to count them all.
type s3UsageJSON struct {
	Objects  int   `json:"objects"`
	Bytes    int64 `json:"bytes"`
	Complete bool  `json:"complete"`
}

// CheckBucket refuses a bucket name that is not one folder name.
func CheckBucket(name string) error {
	if name == "" || len(name) > 255 || name == "." || name == ".." || !utf8.ValidString(name) || strings.ContainsFunc(name, unsafeRune) {
		return web.BadRequest("this is not the name of a bucket")
	}
	return nil
}

// unsafeRune reports a character that has no place in the name of a bucket.
func unsafeRune(r rune) bool { return r == '/' || r == '\\' || r < 0x20 || r == 0x7f }

// checkKey refuses an object key that S3 clients could not use, or that would
// leave its bucket: empty, ".", or ".." path segments.
func checkKey(key string) error {
	if key == "" || len(key) > maxKeyBytes || !utf8.ValidString(key) {
		return web.BadRequest("an object key holds 1 to %d bytes of text", maxKeyBytes)
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return web.BadRequest("an object key cannot start or end with '/', nor hold '//', '.' or '..' as a folder")
		}
	}
	if strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }) {
		return web.BadRequest("an object key cannot hold control characters or backslashes")
	}
	return nil
}

// checkPrefix refuses a prefix that is neither empty nor a folder path ending with '/'.
func checkPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if !strings.HasSuffix(prefix, "/") {
		return web.BadRequest("a folder prefix ends with '/'")
	}
	return checkKey(strings.TrimSuffix(prefix, "/"))
}

// allow accepts a call of the page from an allowed role only: the objects are
// data, which the other users of Drive must not read through this service. A
// change also needs the CSRF token of the session.
func (a API) allow(req *http.Request, change bool) error {
	if a.Authorize == nil {
		return web.Refuse(http.StatusNotImplemented, "ErrNotImplemented", "unas-kitd is read-only: the S3 page is not available")
	}
	if change {
		return a.Authorize(req)
	}
	if role := req.Header.Get("X-UserRole"); !slices.Contains(a.Roles, role) {
		return web.Refuse(http.StatusForbidden, "ErrForbidden", fmt.Sprintf("role %.40q may not use the S3 page", role))
	}
	return nil
}

// client returns a client of the S3 server, or the refusal that tells the page why there is none.
func (a API) client() (*s3Client, error) {
	setup, err := a.Cfg.Load()
	if errors.Is(err, ErrNotConfigured) || errors.Is(err, ErrNotInstalled) {
		return nil, web.Refuse(http.StatusServiceUnavailable, "ErrS3NotInstalled", "the S3 server is not installed: "+err.Error())
	}
	if err != nil {
		return nil, err
	}
	return NewClient(setup)
}

// allowTime gives one call longer than the service gives by default to read its content and write its answer.
func allowTime(w http.ResponseWriter, d time.Duration) {
	deadline := time.Now().Add(d)
	control := http.NewResponseController(w)
	if err := errors.Join(control.SetReadDeadline(deadline), control.SetWriteDeadline(deadline)); err != nil {
		slog.Warn("cannot extend the deadline of a call", "err", err)
	}
}

// handle checks who asks, then runs the call within the given time and answers
// its document. The journal keeps who made a change and the bucket, key or
// prefix it is about, never its body.
func (a API) handle(change bool, limit time.Duration, do s3Call) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if err := a.allow(req, change); err != nil {
			web.RespondError(w, req, err)
			return
		}
		body, status, err := web.ReadJSONBody(w, req)
		if err != nil {
			web.WriteError(w, status, "ErrBadRequest", err.Error())
			return
		}
		client, err := a.client()
		if err != nil {
			web.RespondError(w, req, err)
			return
		}
		allowTime(w, limit+5*time.Second)
		ctx, cancel := context.WithTimeout(req.Context(), limit)
		defer cancel()
		result, err := do(ctx, client, req, body)
		if err != nil {
			web.RespondError(w, req, err)
			return
		}
		if change {
			slog.Info("applied", "method", req.Method, "path", req.URL.Path, "query", web.Clip(req.URL.RawQuery, 300), "user", web.Clip(req.Header.Get("X-UserId"), 64))
		}
		web.WriteJSON(w, http.StatusOK, result)
	}
}

// Routes registers the calls of the S3 page.
func (a API) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+s3Route+"status", a.status)
	mux.HandleFunc("GET "+s3Route+"certificate", a.certificate)
	mux.HandleFunc("GET "+s3Route+"buckets", a.handle(false, s3CallTimeout, listBuckets))
	mux.HandleFunc("POST "+s3Route+"buckets", a.handle(true, s3CallTimeout, createBucket))
	mux.HandleFunc("DELETE "+s3Route+"buckets/{bucket}", a.handle(true, s3PurgeTimeout, deleteBucket))
	mux.HandleFunc("GET "+s3Route+"buckets/{bucket}/objects", a.handle(false, s3CallTimeout, listObjects))
	mux.HandleFunc("DELETE "+s3Route+"buckets/{bucket}/objects", a.handle(true, s3PurgeTimeout, deleteFolder))
	mux.HandleFunc("GET "+s3Route+"buckets/{bucket}/usage", a.handle(false, s3CallTimeout, measure))
	mux.HandleFunc("GET "+s3Route+"buckets/{bucket}/exists", a.handle(false, s3CallTimeout, objectExists))
	mux.HandleFunc("DELETE "+s3Route+"buckets/{bucket}/object", a.handle(true, s3CallTimeout, deleteObject))
	mux.HandleFunc("GET "+s3Route+"buckets/{bucket}/object", a.download)
	mux.HandleFunc("PUT "+s3Route+"buckets/{bucket}/object", a.upload)
}

// status answers GET /ext/s3/status: whether the server is configured,
// installed and running, and what a client needs to connect, secrets excepted.
func (a API) status(w http.ResponseWriter, req *http.Request) {
	if err := a.allow(req, false); err != nil {
		web.RespondError(w, req, err)
		return
	}
	setup, err := a.Cfg.Load()
	doc := s3StatusJSON{State: "running", Share: setup.Share, Folder: s3BucketsFolder, Endpoints: []string{}, KeyIDs: setup.KeyIDs, MaxUploadBytes: MaxUploadBytes}
	if doc.KeyIDs == nil {
		doc.KeyIDs = []string{}
	}
	for _, host := range setup.Hosts {
		doc.Endpoints = append(doc.Endpoints, "https://"+net.JoinHostPort(host, setup.Port))
	}
	switch {
	case errors.Is(err, ErrNotConfigured):
		doc.State, doc.Detail = "not_configured", err.Error()
	case errors.Is(err, ErrNotInstalled):
		doc.State, doc.Detail = "not_installed", err.Error()
	case err != nil:
		slog.Error("read the S3 setup", "err", err)
		doc.State, doc.Detail = "error", err.Error()
	default:
		doc.CertificateExpires = certificateExpiry(setup.Cert)
		doc.State, doc.Detail = Probe(req.Context(), setup)
	}
	web.WriteJSON(w, http.StatusOK, doc)
}

// certificateExpiry returns the day the certificate of the server expires, or nothing when it cannot be read.
func certificateExpiry(certPEM []byte) string {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return ""
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	return cert.NotAfter.UTC().Format(time.RFC3339)
}

// Probe asks the server for its buckets and returns the state the page shows, with its cause.
func Probe(ctx context.Context, setup Setup) (string, string) {
	client, err := NewClient(setup)
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, s3DialTimeout)
		defer cancel()
		_, err = client.Buckets(ctx)
	}
	var refused *web.Refusal
	switch {
	case err == nil:
		return "running", ""
	case errors.As(err, &refused) && refused.Code == "ErrS3Stopped":
		return "stopped", refused.Msg
	}
	slog.Error("probe the S3 server", "err", err)
	return "error", "the S3 server does not answer as expected, see the journal of unas-kitd and of unas-s3"
}

// certificate answers GET /ext/s3/certificate: the certificate the clients must trust. It is not a secret.
func (a API) certificate(w http.ResponseWriter, req *http.Request) {
	if err := a.allow(req, false); err != nil {
		web.RespondError(w, req, err)
		return
	}
	setup, err := a.Cfg.Load()
	if err != nil {
		web.RespondError(w, req, web.Refuse(http.StatusServiceUnavailable, "ErrS3NotInstalled", "no certificate yet: the S3 server is not installed"))
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="unas-s3.crt"`)
	if _, err := w.Write(setup.Cert); err != nil {
		slog.Error("send the S3 certificate", "err", err)
	}
}

// listBuckets answers GET /ext/s3/buckets.
func listBuckets(ctx context.Context, c *s3Client, _ *http.Request, _ json.RawMessage) (any, error) {
	buckets, err := c.Buckets(ctx)
	return map[string][]bucketJSON{"buckets": buckets}, err
}

// createBucket answers POST /ext/s3/buckets: a new top-level folder in the shared drive.
func createBucket(ctx context.Context, c *s3Client, _ *http.Request, body json.RawMessage) (any, error) {
	var in struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, web.BadRequest("body is not a bucket")
	}
	if !bucketNamePattern.MatchString(in.Name) {
		return nil, web.BadRequest("bucket name: 3 to 63 lower-case letters, digits or '-', starting and ending with a letter or digit")
	}
	if err := c.call(ctx, http.MethodPut, in.Name, nil, nil); err != nil {
		return nil, err
	}
	return bucketJSON{Name: in.Name}, nil
}

// expected reads the number of objects the user was shown before asking to delete them.
func expected(req *http.Request) (int, error) {
	count, err := strconv.Atoi(req.URL.Query().Get("expect"))
	if err != nil || count < 0 {
		return 0, web.BadRequest("expect: the number of objects shown before the deletion")
	}
	return count, nil
}

// deleteBucket answers DELETE /ext/s3/buckets/{bucket}?expect=N: its N objects, then the bucket.
func deleteBucket(ctx context.Context, c *s3Client, req *http.Request, _ json.RawMessage) (any, error) {
	bucket := req.PathValue("bucket")
	expect, err := expected(req)
	if err == nil {
		err = CheckBucket(bucket)
	}
	if err != nil {
		return nil, err
	}
	deleted, err := c.purge(ctx, bucket, "", expect)
	if err != nil {
		return nil, err
	}
	if err := c.call(ctx, http.MethodDelete, bucket, nil, nil); err != nil {
		return nil, err
	}
	return map[string]int{"deleted": deleted}, nil
}

// deleteFolder answers DELETE /ext/s3/buckets/{bucket}/objects?prefix=P&expect=N: the N objects below a folder.
func deleteFolder(ctx context.Context, c *s3Client, req *http.Request, _ json.RawMessage) (any, error) {
	bucket, prefix := req.PathValue("bucket"), req.URL.Query().Get("prefix")
	expect, err := expected(req)
	if err == nil {
		err = errors.Join(CheckBucket(bucket), checkPrefix(prefix))
	}
	if err != nil {
		return nil, firstRefusal(err)
	}
	if prefix == "" {
		return nil, web.BadRequest("prefix: the folder to delete")
	}
	deleted, err := c.purge(ctx, bucket, prefix, expect)
	if err != nil {
		return nil, err
	}
	return map[string]int{"deleted": deleted}, nil
}

// firstRefusal returns the refusal an error holds, or the error itself.
func firstRefusal(err error) error {
	var refused *web.Refusal
	if errors.As(err, &refused) {
		return refused
	}
	return err
}

// listObjects answers GET /ext/s3/buckets/{bucket}/objects?prefix=P&token=T:
// the folders and the objects directly below a prefix, one page at a time.
func listObjects(ctx context.Context, c *s3Client, req *http.Request, _ json.RawMessage) (any, error) {
	bucket, prefix := req.PathValue("bucket"), req.URL.Query().Get("prefix")
	if err := errors.Join(CheckBucket(bucket), checkPrefix(prefix)); err != nil {
		return nil, firstRefusal(err)
	}
	page, err := c.list(ctx, bucket, prefix, req.URL.Query().Get("token"), true)
	if err != nil {
		return nil, err
	}
	doc := ListingJSON{Bucket: bucket, Prefix: prefix, Folders: []string{}, Objects: []objectJSON{}}
	for _, folder := range page.Prefixes {
		doc.Folders = append(doc.Folders, folder.Prefix)
	}
	for _, object := range page.Contents {
		doc.Objects = append(doc.Objects, objectJSON{Key: object.Key, Size: object.Size, Modified: object.LastModified})
	}
	if page.IsTruncated {
		doc.Next = page.Next
	}
	return doc, nil
}

// measure answers GET /ext/s3/buckets/{bucket}/usage?prefix=P: how many objects there are below a prefix, and their size.
func measure(ctx context.Context, c *s3Client, req *http.Request, _ json.RawMessage) (any, error) {
	bucket, prefix := req.PathValue("bucket"), req.URL.Query().Get("prefix")
	if err := errors.Join(CheckBucket(bucket), checkPrefix(prefix)); err != nil {
		return nil, firstRefusal(err)
	}
	var usage s3UsageJSON
	until := time.Now().Add(s3UsageBudget)
	complete, err := c.Walk(ctx, bucket, prefix, maxUsagePages, func(_ string, size int64) bool {
		usage.Objects++
		usage.Bytes += size
		return time.Now().Before(until)
	})
	usage.Complete = complete
	return usage, err
}

// objectExists answers GET /ext/s3/buckets/{bucket}/exists?key=K: whether an upload would replace an object.
func objectExists(ctx context.Context, c *s3Client, req *http.Request, _ json.RawMessage) (any, error) {
	bucket, key := req.PathValue("bucket"), req.URL.Query().Get("key")
	if err := errors.Join(CheckBucket(bucket), checkKey(key)); err != nil {
		return nil, firstRefusal(err)
	}
	resp, err := c.send(ctx, http.MethodHead, bucket+"/"+key, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return map[string]bool{"exists": true}, nil
	case http.StatusNotFound:
		return map[string]bool{"exists": false}, nil
	}
	return nil, RefusalOf(resp)
}

// deleteObject answers DELETE /ext/s3/buckets/{bucket}/object?key=K.
func deleteObject(ctx context.Context, c *s3Client, req *http.Request, _ json.RawMessage) (any, error) {
	bucket, key := req.PathValue("bucket"), req.URL.Query().Get("key")
	if err := errors.Join(CheckBucket(bucket), checkKey(key)); err != nil {
		return nil, firstRefusal(err)
	}
	if err := c.call(ctx, http.MethodDelete, bucket+"/"+key, nil, nil); err != nil {
		return nil, err
	}
	return map[string]string{"deleted": key}, nil
}
