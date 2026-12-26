package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	s3Region = "us-east-1"

	s3DialTimeout = 3 * time.Second
	s3CallTimeout = 8 * time.Second

	ListPageKeys = 1000
	// s3TimeLayout is how the page gets the dates of S3: to the millisecond, in UTC.
	s3TimeLayout = "2006-01-02T15:04:05.000Z"
)

// s3Client sends the calls of the page to the S3 server, through the AWS SDK.
type s3Client struct {
	api *awss3.Client
}

// Place is where a listing reads: a bucket and a prefix in it.
type Place struct {
	Bucket, Prefix string
}

// listPage is one page of a listing: the folders and the objects, and the
// token of the next page, empty on the last one.
type listPage struct {
	folders []string
	objects []objectJSON
	next    string
}

// NewClient returns a client that reaches the server on the loopback, under
// the first name its certificate was made for, and trusts that certificate
// only. A call is sent once: the page shows a failure, it does not wait.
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
	keys := aws.Credentials{AccessKeyID: setup.KeyIDs[0], SecretAccessKey: setup.Secret}
	return &s3Client{api: awss3.New(awss3.Options{
		Region:       s3Region,
		BaseEndpoint: aws.String("https://" + net.JoinHostPort(setup.Hosts[0], setup.Port)),
		UsePathStyle: true,
		Credentials:  aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return keys, nil }),
		HTTPClient:   &http.Client{Transport: transport},
		Retryer:      aws.NopRetryer{},
		// rclone serves plain S3: no checksum trailer on what is sent, none asked of what is read.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})}, nil
}

// RefusalOf turns a failed call of the S3 server into what the page shows.
func RefusalOf(err error) error {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return web.Refuse(http.StatusServiceUnavailable, "ErrS3Stopped", "the S3 server is not running")
	}
	var answer smithy.APIError
	if !errors.As(err, &answer) {
		return fmt.Errorf("call the S3 server: %w", err)
	}
	switch answer.ErrorCode() {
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
	status := 0
	var response *awshttp.ResponseError
	if errors.As(err, &response) {
		status = response.HTTPStatusCode()
	}
	return web.Refuse(http.StatusBadGateway, "ErrS3", fmt.Sprintf("the S3 server answered %d %.60q", status, answer.ErrorCode()))
}

// stamp writes a date of S3 as the page reads it, and nothing for no date.
func stamp(at *time.Time) string {
	if at == nil {
		return ""
	}
	return at.UTC().Format(s3TimeLayout)
}

// Buckets lists the buckets, by name.
func (c *s3Client) Buckets(ctx context.Context) ([]bucketJSON, error) {
	out, err := c.api.ListBuckets(ctx, &awss3.ListBucketsInput{})
	if err != nil {
		return nil, RefusalOf(err)
	}
	list := make([]bucketJSON, 0, len(out.Buckets))
	for _, b := range out.Buckets {
		list = append(list, bucketJSON{Name: aws.ToString(b.Name), Created: stamp(b.CreationDate)})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// createBucket creates a bucket: a new top-level folder in the shared drive.
func (c *s3Client) createBucket(ctx context.Context, name string) error {
	_, err := c.api.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: &name})
	return refusalOrNil(err)
}

// deleteBucket deletes an empty bucket.
func (c *s3Client) deleteBucket(ctx context.Context, name string) error {
	_, err := c.api.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: &name})
	return refusalOrNil(err)
}

// deleteObject deletes one object.
func (c *s3Client) deleteObject(ctx context.Context, bucket, key string) error {
	_, err := c.api.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: &bucket, Key: &key})
	return refusalOrNil(err)
}

// refusalOrNil is RefusalOf for a call that may have succeeded.
func refusalOrNil(err error) error {
	if err == nil {
		return nil
	}
	return RefusalOf(err)
}

// exists reports whether an object is there.
func (c *s3Client) exists(ctx context.Context, bucket, key string) (bool, error) {
	_, err := c.api.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: &bucket, Key: &key})
	var answer smithy.APIError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &answer) && answer.ErrorCode() == "NotFound":
		return false, nil
	}
	return false, RefusalOf(err)
}

// list returns one page of the objects of a bucket below a prefix: the direct
// content only when folders is set, everything below otherwise.
func (c *s3Client) list(ctx context.Context, where Place, token string, folders bool) (listPage, error) {
	in := &awss3.ListObjectsV2Input{Bucket: &where.Bucket, Prefix: &where.Prefix, MaxKeys: aws.Int32(ListPageKeys)}
	if folders {
		in.Delimiter = aws.String("/")
	}
	if token != "" {
		in.ContinuationToken = &token
	}
	out, err := c.api.ListObjectsV2(ctx, in)
	if err != nil {
		return listPage{}, RefusalOf(err)
	}
	page := listPage{folders: []string{}, objects: []objectJSON{}}
	for _, folder := range out.CommonPrefixes {
		page.folders = append(page.folders, aws.ToString(folder.Prefix))
	}
	for _, object := range out.Contents {
		page.objects = append(page.objects, objectJSON{Key: aws.ToString(object.Key), Size: aws.ToInt64(object.Size), Modified: stamp(object.LastModified)})
	}
	if aws.ToBool(out.IsTruncated) {
		page.next = aws.ToString(out.NextContinuationToken)
	}
	return page, nil
}

// Walk visits every object below a prefix, page after page, until visit
// returns false or maxPages pages were read. It reports whether it saw them all.
func (c *s3Client) Walk(ctx context.Context, where Place, maxPages int, visit func(key string, size int64) bool) (bool, error) {
	token := ""
	for range maxPages {
		page, err := c.list(ctx, where, token, false)
		if err != nil {
			return false, err
		}
		for _, object := range page.objects {
			if !visit(object.Key, object.Size) {
				return false, nil
			}
		}
		if page.next == "" {
			return true, nil
		}
		token = page.next
	}
	return false, nil
}

// purge deletes the objects below a prefix. It refuses when there are more
// than maxPurgeKeys, or when their number is not the one the user was shown.
func (c *s3Client) purge(ctx context.Context, where Place, expect int) (int, error) {
	var keys []string
	complete, err := c.Walk(ctx, where, 2, func(key string, _ int64) bool {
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
		if err := c.deleteObject(ctx, where.Bucket, key); err != nil {
			return done, fmt.Errorf("delete object %d of %d: %w", done+1, len(keys), err)
		}
	}
	return len(keys), nil
}

// get opens an object: its content, which the caller closes, and its size, negative when the server does not tell it.
func (c *s3Client) get(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error) {
	out, err := c.api.GetObject(ctx, &awss3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return nil, 0, RefusalOf(err)
	}
	size := int64(-1)
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

// upload is an object to write: where, its content and its size.
type upload struct {
	bucket, key string
	body        io.Reader
	size        int64
}

// put writes an object as its content arrives, in one request. The content
// is not signed: it is read once, and the connection is encrypted.
func (c *s3Client) put(ctx context.Context, u upload) error {
	body := u.body
	if u.size == 0 {
		body = bytes.NewReader(nil)
	}
	_, err := c.api.PutObject(ctx, &awss3.PutObjectInput{Bucket: &u.bucket, Key: &u.key, Body: body, ContentLength: &u.size},
		awss3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware))
	return refusalOrNil(err)
}
