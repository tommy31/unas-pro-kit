package s3_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

func TestAnObjectIsDownloadedAsAFileNeverAsAPage(t *testing.T) {
	b := newS3Bench(t)
	resp, got := b.call(t, http.MethodGet, "buckets/photos/object?key="+url.QueryEscape("2026/b c+d.jpg"), nil, nil)
	if resp.StatusCode != http.StatusOK || got != "bb" {
		t.Fatalf("got %d %q", resp.StatusCode, got)
	}
	want := map[string]string{
		"Content-Type": "application/octet-stream", "Content-Disposition": "attachment; filename*=UTF-8''b%20c%2Bd.jpg",
		"X-Content-Type-Options": "nosniff", "X-Accel-Buffering": "no", "Content-Length": "2", "Access-Control-Allow-Origin": "",
	}
	for name, value := range want {
		if resp.Header.Get(name) != value {
			t.Errorf("header %s: got %q, want %q", name, resp.Header.Get(name), value)
		}
	}
	for path, status := range map[string]int{
		"buckets/photos/object?key=none.txt": http.StatusNotFound, "buckets/missing/object?key=a": http.StatusNotFound,
		"buckets/photos/object": http.StatusBadRequest, "buckets/photos/object?key=..%2Fa": http.StatusBadRequest,
	} {
		if resp, got := b.call(t, http.MethodGet, path, nil, nil); resp.StatusCode != status {
			t.Errorf("GET %s: got %d %s, want %d", path, resp.StatusCode, got, status)
		}
	}
	if b.journal.Applied() != 0 {
		t.Errorf("a download is not a change: %s", b.journal.String())
	}
}

func TestAnObjectIsUploadedAsItArrives(t *testing.T) {
	b := newS3Bench(t)
	content := strings.Repeat("0123456789", 100_000)
	path := "buckets/backup/object?key=" + url.QueryEscape("dir/été 1+1.bin")
	resp, got := b.call(t, http.MethodPut, path, strings.NewReader(content), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(got, `"bytes":1000000`) {
		t.Fatalf("got %d %s", resp.StatusCode, got)
	}
	if string(b.fake.buckets["backup"]["dir/été 1+1.bin"]) != content {
		t.Error("the object differs from what was sent")
	}
	if resp, got := b.call(t, http.MethodPut, "buckets/backup/object?key=empty", strings.NewReader(""), nil); resp.StatusCode != http.StatusOK {
		t.Errorf("empty object: got %d %s", resp.StatusCode, got)
	}
	if content, found := b.fake.buckets["backup"]["empty"]; !found || len(content) != 0 {
		t.Error("the empty object was not created")
	}
	if resp, got := b.call(t, http.MethodPut, "buckets/backup/object?key=x", io.NopCloser(strings.NewReader("no length")), nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("upload without a length: got %d %s, want 413", resp.StatusCode, got)
	}
	for path, status := range map[string]int{"buckets/missing/object?key=a": http.StatusNotFound, "buckets/backup/object?key=a%2F": http.StatusBadRequest} {
		if resp, got := b.call(t, http.MethodPut, path, strings.NewReader("data"), nil); resp.StatusCode != status {
			t.Errorf("PUT %s: got %d %s, want %d", path, resp.StatusCode, got, status)
		}
	}
	logged := b.journal.String()
	if !strings.Contains(logged, `method=PUT path="backup/dir/été 1+1.bin" bytes=1000000 user=`+testkit.User) || strings.Contains(logged, "0123456789") {
		t.Errorf("journal: %.600s", logged)
	}
}

func TestAnUploadLargerThanTheLimitIsRefusedBeforeItIsRead(t *testing.T) {
	b := newS3Bench(t)
	conn, err := net.Dial("tcp", b.api.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "PUT %s%sbuckets/backup/object?key=big HTTP/1.1\r\nHost: nas\r\nX-UserId: %s\r\nX-UserRole: owner\r\n"+
		"X-Expected-Csrf-Token: %s\r\nX-Provided-Csrf-Token: %s\r\nContent-Length: %d\r\n\r\n", web.DrivePrefix, s3Path, testkit.User, csrfToken, csrfToken, int64(s3.MaxUploadBytes)+1)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || b.fake.sawCall("PUT") || b.journal.Applied() != 0 {
		t.Errorf("got %d, calls %v, journal %q", resp.StatusCode, b.fake.calls, b.journal.String())
	}
}
