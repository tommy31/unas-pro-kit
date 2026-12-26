package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const (
	// Source is where the files of the releases of the kit are published.
	Source = "https://github.com/tommy31/unas-pro-kit/releases/download"
	// maxSumsBytes is more than the sums of one archive or their signature take.
	maxSumsBytes = 4 << 10
	// maxArchiveBytes is several times the archive of a release.
	maxArchiveBytes = 128 << 20
	// userAgent names the kit and nothing of the NAS it runs on.
	userAgent = "unas-pro-kit"
)

// errNotHTTPS refuses a download that would leave HTTPS.
var errNotHTTPS = errors.New("the files of a release are read over HTTPS only")

// httpsOnly keeps a redirection of the publisher on HTTPS, and short.
func httpsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return errNotHTTPS
	}
	if len(via) >= 5 {
		return errors.New("too many redirections")
	}
	return nil
}

// get copies one file of a release into w, and refuses a file over limit bytes.
func (u *Updater) get(ctx context.Context, version, name string, w io.Writer, limit int64) error {
	if !strings.HasPrefix(u.Source, "https://") {
		return errNotHTTPS
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Source+"/"+version+"/"+name, nil)
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := u.Client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: the server answered %d", name, resp.StatusCode)
	}
	copied, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	if copied > limit {
		return fmt.Errorf("download %s: it is over %d bytes", name, limit)
	}
	return nil
}

// small returns one small file of a release.
func (u *Updater) small(ctx context.Context, version, name string) ([]byte, error) {
	var content bytes.Buffer
	if err := u.get(ctx, version, name, &content, maxSumsBytes); err != nil {
		return nil, err
	}
	return content.Bytes(), nil
}

// archive downloads the archive of a version to path, and refuses one whose
// SHA-256 is not the one the signed sums give.
func (u *Updater) archive(ctx context.Context, version, path string, sum []byte) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("keep the archive: %w", err)
	}
	defer func() {
		if closed := file.Close(); err == nil && closed != nil {
			err = fmt.Errorf("keep the archive: %w", closed)
		}
	}()
	digest := sha256.New()
	if err := u.get(ctx, version, archiveName(version), io.MultiWriter(file, digest), u.ArchiveLimit); err != nil {
		return err
	}
	if !bytes.Equal(digest.Sum(nil), sum) {
		return fmt.Errorf("%s does not have the SHA-256 of the signed sums", archiveName(version))
	}
	return nil
}
