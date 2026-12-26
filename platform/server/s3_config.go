package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	s3SharePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	s3PortPattern   = regexp.MustCompile(`^[1-9][0-9]{3,4}$`)
	s3HostPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	authPairPattern = regexp.MustCompile(`"([A-Za-z0-9]{3,128}),([A-Za-z0-9]{16,128})"`)
	authLinePattern = regexp.MustCompile(`^RCLONE_AUTH_KEY='"[A-Za-z0-9]{3,128},[A-Za-z0-9]{16,128}"(,"[A-Za-z0-9]{3,128},[A-Za-z0-9]{16,128}")*'\n?$`)

	errS3NotConfigured = errors.New("the settings name no shared drive for S3")
	errS3NotInstalled  = errors.New("s3-install.sh has not created the certificate and the key pairs")
)

// s3Config says where the NAS keeps what the page needs: the settings file of
// the integration, and the directory where s3-install.sh puts the certificate
// and the key pairs.
type s3Config struct{ settings, dir string }

// s3Setup is what s3-install.sh left: where the server listens, the
// certificate to trust, and one key pair. The secret never leaves the service.
type s3Setup struct {
	share  string
	port   string
	hosts  []string
	cert   []byte
	keyIDs []string
	secret string
}

// settingValue returns the last value a settings file gives to a setting, as
// the shell scripts of the NAS read it.
func settingValue(text, name string) string {
	value := ""
	for _, line := range strings.Split(text, "\n") {
		if rest, found := strings.CutPrefix(line, name+"="); found {
			value = rest
		}
	}
	return value
}

// load reads the S3 settings, then the certificate and the key pairs.
func (c s3Config) load() (s3Setup, error) {
	raw, err := os.ReadFile(c.settings)
	if errors.Is(err, os.ErrNotExist) {
		return s3Setup{}, errS3NotConfigured
	}
	if err != nil {
		return s3Setup{}, fmt.Errorf("read the settings: %w", err)
	}
	text := string(raw)
	setup := s3Setup{share: settingValue(text, "S3_SHARE"), port: settingValue(text, "S3_PORT")}
	hosts := settingValue(text, "S3_HOSTS")
	if setup.share == "" || hosts == "" {
		return setup, errS3NotConfigured
	}
	setup.hosts = strings.Split(hosts, ",")
	valid := s3SharePattern.MatchString(setup.share) && s3PortPattern.MatchString(setup.port)
	for _, host := range setup.hosts {
		valid = valid && s3HostPattern.MatchString(host)
	}
	if !valid {
		return setup, fmt.Errorf("the S3 settings of %s are malformed: run s3-install.sh, which says what to fix", c.settings)
	}
	return c.loadCredentials(setup)
}

// loadCredentials adds the certificate and the key pairs to the setup.
func (c s3Config) loadCredentials(setup s3Setup) (s3Setup, error) {
	cert, certErr := os.ReadFile(filepath.Join(c.dir, "tls.crt"))
	auth, authErr := os.ReadFile(filepath.Join(c.dir, "auth.env"))
	if errors.Is(certErr, os.ErrNotExist) || errors.Is(authErr, os.ErrNotExist) {
		return setup, errS3NotInstalled
	}
	if err := errors.Join(certErr, authErr); err != nil {
		return setup, fmt.Errorf("read the S3 credentials: %w", err)
	}
	if !authLinePattern.Match(auth) {
		return setup, fmt.Errorf("%s is malformed: run s3-install.sh, which says what to fix", filepath.Join(c.dir, "auth.env"))
	}
	setup.cert = cert
	for i, pair := range authPairPattern.FindAllSubmatch(auth, -1) {
		setup.keyIDs = append(setup.keyIDs, string(pair[1]))
		if i == 0 {
			setup.secret = string(pair[2])
		}
	}
	return setup, nil
}
