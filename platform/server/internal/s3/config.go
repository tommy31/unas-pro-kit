package s3

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	SharePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	s3PortPattern   = regexp.MustCompile(`^[1-9][0-9]{3,4}$`)
	s3HostPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	authPairPattern = regexp.MustCompile(`"([A-Za-z0-9]{3,128}),([A-Za-z0-9]{16,128})"`)
	authLinePattern = regexp.MustCompile(`^RCLONE_AUTH_KEY='"[A-Za-z0-9]{3,128},[A-Za-z0-9]{16,128}"(,"[A-Za-z0-9]{3,128},[A-Za-z0-9]{16,128}")*'\n?$`)

	ErrNotConfigured = errors.New("the settings name no shared drive for S3")
	ErrNotInstalled  = errors.New("s3-install.sh has not created the certificate and the key pairs")
)

// Config says where the NAS keeps what the page needs: the settings file of
// the integration, and the directory where s3-install.sh puts the certificate
// and the key pairs.
type Config struct{ Settings, Dir string }

// Setup is what s3-install.sh left: where the server listens, the
// certificate to trust, and one key pair. The secret never leaves the service.
type Setup struct {
	Share  string
	Port   string
	Hosts  []string
	Cert   []byte
	KeyIDs []string
	Secret string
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

// Load reads the S3 settings, then the certificate and the key pairs.
func (c Config) Load() (Setup, error) {
	raw, err := os.ReadFile(c.Settings)
	if errors.Is(err, os.ErrNotExist) {
		return Setup{}, ErrNotConfigured
	}
	if err != nil {
		return Setup{}, fmt.Errorf("read the settings: %w", err)
	}
	text := string(raw)
	setup := Setup{Share: settingValue(text, "S3_SHARE"), Port: settingValue(text, "S3_PORT")}
	hosts := settingValue(text, "S3_HOSTS")
	if setup.Share == "" || hosts == "" {
		return setup, ErrNotConfigured
	}
	setup.Hosts = strings.Split(hosts, ",")
	valid := SharePattern.MatchString(setup.Share) && s3PortPattern.MatchString(setup.Port)
	for _, host := range setup.Hosts {
		valid = valid && s3HostPattern.MatchString(host)
	}
	if !valid {
		return setup, fmt.Errorf("the S3 settings of %s are malformed: run s3-install.sh, which says what to fix", c.Settings)
	}
	return c.loadCredentials(setup)
}

// loadCredentials adds the certificate and the key pairs to the setup.
func (c Config) loadCredentials(setup Setup) (Setup, error) {
	cert, certErr := os.ReadFile(filepath.Join(c.Dir, "tls.crt"))
	auth, authErr := os.ReadFile(filepath.Join(c.Dir, "auth.env"))
	if errors.Is(certErr, os.ErrNotExist) || errors.Is(authErr, os.ErrNotExist) {
		return setup, ErrNotInstalled
	}
	if err := errors.Join(certErr, authErr); err != nil {
		return setup, fmt.Errorf("read the S3 credentials: %w", err)
	}
	if !authLinePattern.Match(auth) {
		return setup, fmt.Errorf("%s is malformed: run s3-install.sh, which says what to fix", filepath.Join(c.Dir, "auth.env"))
	}
	setup.Cert = cert
	for i, pair := range authPairPattern.FindAllSubmatch(auth, -1) {
		setup.KeyIDs = append(setup.KeyIDs, string(pair[1]))
		if i == 0 {
			setup.Secret = string(pair[2])
		}
	}
	return setup, nil
}
