package s3

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	s3Region         = "us-east-1"
	s3SignedHeaders  = "host;x-amz-content-sha256;x-amz-date"
	unsignedPayload  = "UNSIGNED-PAYLOAD"
	EmptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	s3DialTimeout = 3 * time.Second
	s3CallTimeout = 8 * time.Second

	maxAnswerBytes = 8 << 20
	ListPageKeys   = 1000
)

// s3Client signs and sends the calls of the page to the S3 server.
type s3Client struct {
	host   string
	keyID  string
	secret string
	http   *http.Client
	now    func() time.Time
}

// listResult is the answer of S3 to ListObjectsV2.
type listResult struct {
	IsTruncated bool   `xml:"IsTruncated"`
	Next        string `xml:"NextContinuationToken"`
	Prefixes    []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

// NewClient returns a client that reaches the server on the loopback, under
// the first name its certificate was made for, and trusts that certificate only.
func NewClient(setup Setup) (*s3Client, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(setup.Cert) {
		return nil, errors.New("the S3 certificate file holds no certificate")
	}
	loopback := net.JoinHostPort("127.0.0.1", setup.Port)
	dialer := &net.Dialer{Timeout: s3DialTimeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, loopback)
		},
		TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: s3DialTimeout,
		DisableKeepAlives:   true,
	}
	return &s3Client{
		host:  net.JoinHostPort(setup.Hosts[0], setup.Port),
		keyID: setup.KeyIDs[0], secret: setup.Secret,
		http: &http.Client{Transport: transport}, now: time.Now,
	}, nil
}

// Escape encodes a part of a path or of a query the way AWS signature
// version 4 expects: everything but letters, digits, '-', '_', '.' and '~'.
func Escape(text string, keepSlash bool) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		plain := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0
		if plain || (keepSlash && c == '/') {
			out.WriteByte(c)
			continue
		}
		fmt.Fprintf(&out, "%%%02X", c)
	}
	return out.String()
}

// Query writes a query in the canonical form of the signature: sorted and encoded.
func Query(query url.Values) string {
	names := make([]string, 0, len(query))
	for name := range query {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, Escape(name, false)+"="+Escape(query.Get(name), false))
	}
	return strings.Join(parts, "&")
}

// hmacSHA256 returns the keyed hash of a text.
func hmacSHA256(key []byte, text string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return mac.Sum(nil)
}

// SignV4 adds the AWS signature version 4 to a request whose path and query
// are already in canonical form.
func SignV4(req *http.Request, keyID, secret, payloadHash string, now time.Time) {
	stamp := now.UTC().Format("20060102T150405Z")
	day := stamp[:8]
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	canonical := strings.Join([]string{
		req.Method, req.URL.EscapedPath(), req.URL.RawQuery,
		"host:" + req.Host + "\nx-amz-content-sha256:" + payloadHash + "\nx-amz-date:" + stamp + "\n",
		s3SignedHeaders, payloadHash,
	}, "\n")
	scope := day + "/" + s3Region + "/s3/aws4_request"
	digest := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(digest[:])
	key := []byte("AWS4" + secret)
	for _, part := range []string{day, s3Region, "s3", "aws4_request"} {
		key = hmacSHA256(key, part)
	}
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		keyID, scope, s3SignedHeaders, hex.EncodeToString(hmacSHA256(key, toSign))))
}

// send signs one call and returns the answer of the server, which the caller
// closes. body is nil for a call without content; size is its length otherwise.
func (c *s3Client) send(ctx context.Context, method, resource string, query url.Values, body io.Reader, size int64) (*http.Response, error) {
	target := "https://" + c.host + Escape("/"+resource, true)
	if len(query) > 0 {
		target += "?" + Query(query)
	}
	hash := EmptyPayloadHash
	if body == nil || size == 0 {
		body = http.NoBody
	} else {
		hash = unsignedPayload
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("build the S3 call: %w", err)
	}
	req.ContentLength = size
	SignV4(req, c.keyID, c.secret, hash, c.now())
	resp, err := c.http.Do(req)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return nil, web.Refuse(http.StatusServiceUnavailable, "ErrS3Stopped", "the S3 server is not running")
	}
	if err != nil {
		return nil, fmt.Errorf("call the S3 server: %w", err)
	}
	return resp, nil
}

// RefusalOf turns an answer of the S3 server that is not a success into what the page shows.
func RefusalOf(resp *http.Response) error {
	var doc struct {
		Code string `xml:"Code"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err == nil {
		err = xml.Unmarshal(raw, &doc)
	}
	if err != nil {
		log.Printf("WARNING unreadable error of the S3 server (HTTP %d): %v", resp.StatusCode, err)
	}
	switch doc.Code {
	case "NoSuchBucket":
		return web.Refuse(http.StatusNotFound, "ErrNotFound", "this bucket no longer exists")
	case "NoSuchKey":
		return web.Refuse(http.StatusNotFound, "ErrNotFound", "this object no longer exists")
	case "BucketAlreadyExists", "BucketAlreadyOwnedByYou":
		return web.Conflict("a bucket with this name already exists")
	case "BucketNotEmpty":
		return web.Conflict("the bucket is not empty: it may hold folders without any object, which only Drive or SMB can remove")
	case "InvalidBucketName", "InvalidArgument":
		return web.BadRequest("the S3 server refuses this name")
	}
	return web.Refuse(http.StatusBadGateway, "ErrS3", fmt.Sprintf("the S3 server answered %d %.60q", resp.StatusCode, doc.Code))
}

// call sends a call without content and decodes its XML answer into out, when out is not nil.
func (c *s3Client) call(ctx context.Context, method, resource string, query url.Values, out any) error {
	resp, err := c.send(ctx, method, resource, query, nil, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return RefusalOf(resp)
	}
	if out == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return fmt.Errorf("read the answer of the S3 server: %w", err)
	}
	if err := xml.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode the answer of the S3 server: %w", err)
	}
	return nil
}

// Buckets lists the buckets, by name.
func (c *s3Client) Buckets(ctx context.Context) ([]bucketJSON, error) {
	var doc struct {
		Buckets []struct {
			Name         string `xml:"Name"`
			CreationDate string `xml:"CreationDate"`
		} `xml:"Buckets>Bucket"`
	}
	if err := c.call(ctx, http.MethodGet, "", nil, &doc); err != nil {
		return nil, err
	}
	list := make([]bucketJSON, 0, len(doc.Buckets))
	for _, b := range doc.Buckets {
		list = append(list, bucketJSON{Name: b.Name, Created: b.CreationDate})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// list returns one page of the objects of a bucket below a prefix: the direct
// content only when folders is set, everything below otherwise.
func (c *s3Client) list(ctx context.Context, bucket, prefix, token string, folders bool) (listResult, error) {
	query := url.Values{"list-type": {"2"}, "max-keys": {strconv.Itoa(ListPageKeys)}, "prefix": {prefix}}
	if folders {
		query.Set("delimiter", "/")
	}
	if token != "" {
		query.Set("continuation-token", token)
	}
	var page listResult
	err := c.call(ctx, http.MethodGet, bucket, query, &page)
	return page, err
}

// Walk visits every object below a prefix, page after page, until visit
// returns false or maxPages pages were read. It reports whether it saw them all.
func (c *s3Client) Walk(ctx context.Context, bucket, prefix string, maxPages int, visit func(key string, size int64) bool) (bool, error) {
	token := ""
	for range maxPages {
		page, err := c.list(ctx, bucket, prefix, token, false)
		if err != nil {
			return false, err
		}
		for _, object := range page.Contents {
			if !visit(object.Key, object.Size) {
				return false, nil
			}
		}
		if !page.IsTruncated || page.Next == "" {
			return true, nil
		}
		token = page.Next
	}
	return false, nil
}

// purge deletes the objects below a prefix. It refuses when there are more
// than maxPurgeKeys, or when their number is not the one the user was shown.
func (c *s3Client) purge(ctx context.Context, bucket, prefix string, expect int) (int, error) {
	var keys []string
	complete, err := c.Walk(ctx, bucket, prefix, 2, func(key string, _ int64) bool {
		keys = append(keys, key)
		return len(keys) <= MaxPurgeKeys
	})
	if err != nil {
		return 0, err
	}
	if !complete {
		return 0, web.Conflict("more than %d objects: delete them with an S3 client, or delete the folder in Drive", MaxPurgeKeys)
	}
	if len(keys) != expect {
		return 0, web.Conflict("there are now %d objects, not %d: look at the content again before deleting it", len(keys), expect)
	}
	for done, key := range keys {
		if err := c.call(ctx, http.MethodDelete, bucket+"/"+key, nil, nil); err != nil {
			return done, fmt.Errorf("delete object %d of %d: %w", done+1, len(keys), err)
		}
	}
	return len(keys), nil
}
