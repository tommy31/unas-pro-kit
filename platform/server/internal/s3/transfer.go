package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	s3TransferTimeout = 30 * time.Minute
	// nginx refuses a larger request body before the service sees it.
	MaxUploadBytes = 1 << 30
)

// transfer checks who asks and what object a download or an upload is about.
// It returns the client, the bucket and the key, or answers the refusal and returns nil.
func (a API) transfer(w http.ResponseWriter, req *http.Request, change bool) (*s3Client, string, string) {
	bucket, key := req.PathValue("bucket"), req.URL.Query().Get("key")
	err := a.allow(req, change)
	if err == nil {
		err = firstRefusal(errors.Join(CheckBucket(bucket), checkKey(key)))
	}
	var client *s3Client
	if err == nil {
		client, err = a.client()
	}
	if err != nil {
		web.RespondError(w, req, err)
		return nil, "", ""
	}
	return client, bucket, key
}

// download answers GET /ext/s3/buckets/{bucket}/object?key=K with the object,
// always as a file to save: an object must never run as a page of UniFi OS.
func (a API) download(w http.ResponseWriter, req *http.Request) {
	client, bucket, key := a.transfer(w, req, false)
	if client == nil {
		return
	}
	resource := bucket + "/" + key
	allowTime(w, s3TransferTimeout)
	ctx, cancel := context.WithTimeout(req.Context(), s3TransferTimeout)
	defer cancel()
	content, length, err := client.get(ctx, bucket, key)
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	defer content.Close()
	header := w.Header()
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Disposition", "attachment; filename*=UTF-8''"+encodeFilename(path.Base(key)))
	header.Set("X-Content-Type-Options", "nosniff")
	// nginx would otherwise keep up to 1 GB of the object on the system disk when the browser is slow.
	header.Set("X-Accel-Buffering", "no")
	if length >= 0 {
		header.Set("Content-Length", strconv.FormatInt(length, 10))
	}
	slog.Info("S3 download", "object", resource, "user", web.Clip(req.Header.Get("X-UserId"), 40))
	if _, err := io.Copy(w, content); err != nil {
		slog.Warn("S3 download interrupted", "object", resource, "err", err)
	}
}

// upload answers PUT /ext/s3/buckets/{bucket}/object?key=K: the content goes
// to the S3 server as it arrives, in one request, which rclone writes to disk
// as it arrives too. Nothing is held in memory.
func (a API) upload(w http.ResponseWriter, req *http.Request) {
	client, bucket, key := a.transfer(w, req, true)
	if client == nil {
		return
	}
	resource := bucket + "/" + key
	size := req.ContentLength
	if size < 0 || size > MaxUploadBytes {
		web.RespondError(w, req, web.Refuse(http.StatusRequestEntityTooLarge, "ErrTooLarge",
			fmt.Sprintf("an upload from this page holds at most %d bytes and says its size: use an S3 client for more", int64(MaxUploadBytes))))
		return
	}
	allowTime(w, s3TransferTimeout)
	ctx, cancel := context.WithTimeout(req.Context(), s3TransferTimeout)
	defer cancel()
	if err := client.put(ctx, upload{bucket: bucket, key: key, body: req.Body, size: size}); err != nil {
		web.RespondError(w, req, err)
		return
	}
	slog.Info("applied", "method", req.Method, "path", web.Clip(resource, 200), "bytes", size, "user", web.Clip(req.Header.Get("X-UserId"), 64))
	web.WriteJSON(w, http.StatusOK, map[string]any{"object": resource, "bytes": size})
}

// encodeFilename writes the name of a downloaded file for a header
// (RFC 5987): everything but letters, digits, '-', '_', '.' and '~' is encoded.
func encodeFilename(name string) string {
	var out strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			out.WriteByte(c)
			continue
		}
		fmt.Fprintf(&out, "%%%02X", c)
	}
	return out.String()
}
