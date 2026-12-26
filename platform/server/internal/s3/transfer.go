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
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	s3TransferTimeout = 30 * time.Minute
	// nginx refuses a larger request body before the service sees it.
	MaxUploadBytes = 1 << 30
)

// transfer checks who asks and what object a download or an upload is about.
// It returns the client and the object, or answers the refusal and returns nil.
func (a API) transfer(w http.ResponseWriter, req *http.Request, change bool) (*s3Client, string) {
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
		return nil, ""
	}
	return client, bucket + "/" + key
}

// download answers GET /ext/s3/buckets/{bucket}/object?key=K with the object,
// always as a file to save: an object must never run as a page of UniFi OS.
func (a API) download(w http.ResponseWriter, req *http.Request) {
	client, resource := a.transfer(w, req, false)
	if client == nil {
		return
	}
	allowTime(w, s3TransferTimeout)
	ctx, cancel := context.WithTimeout(req.Context(), s3TransferTimeout)
	defer cancel()
	resp, err := client.send(ctx, http.MethodGet, resource, nil, nil, 0)
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		web.RespondError(w, req, RefusalOf(resp))
		return
	}
	header := w.Header()
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Disposition", "attachment; filename*=UTF-8''"+Escape(path.Base(resource), false))
	header.Set("X-Content-Type-Options", "nosniff")
	// nginx would otherwise keep up to 1 GB of the object on the system disk when the browser is slow.
	header.Set("X-Accel-Buffering", "no")
	if resp.ContentLength >= 0 {
		header.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	slog.Info("S3 download", "object", resource, "user", web.Clip(req.Header.Get("X-UserId"), 40))
	if _, err := io.Copy(w, resp.Body); err != nil {
		slog.Warn("S3 download interrupted", "object", resource, "err", err)
	}
}

// upload answers PUT /ext/s3/buckets/{bucket}/object?key=K: the content goes
// to the S3 server as it arrives, in one request, which rclone writes to disk
// as it arrives too. Nothing is held in memory.
func (a API) upload(w http.ResponseWriter, req *http.Request) {
	client, resource := a.transfer(w, req, true)
	if client == nil {
		return
	}
	size := req.ContentLength
	if size < 0 || size > MaxUploadBytes {
		web.RespondError(w, req, web.Refuse(http.StatusRequestEntityTooLarge, "ErrTooLarge",
			fmt.Sprintf("an upload from this page holds at most %d bytes and says its size: use an S3 client for more", int64(MaxUploadBytes))))
		return
	}
	allowTime(w, s3TransferTimeout)
	ctx, cancel := context.WithTimeout(req.Context(), s3TransferTimeout)
	defer cancel()
	resp, err := client.send(ctx, http.MethodPut, resource, nil, req.Body, size)
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		web.RespondError(w, req, RefusalOf(resp))
		return
	}
	slog.Info("applied", "method", req.Method, "path", web.Clip(resource, 200), "bytes", size, "user", web.Clip(req.Header.Get("X-UserId"), 64))
	web.WriteJSON(w, http.StatusOK, map[string]any{"object": resource, "bytes": size})
}
