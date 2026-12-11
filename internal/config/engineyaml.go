package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

// EngineConfig contains engine-wide operator settings.
type EngineConfig struct {
	Admin AdminConfig `yaml:"admin"`
}

// AdminConfig contains operator settings for the admin API.
type AdminConfig struct {
	Remote RemoteConfig `yaml:"remote"`
}

// RemoteConfig configures the opt-in remote admin listener.
type RemoteConfig struct {
	Enabled           bool            `yaml:"enabled"`
	Listen            string          `yaml:"listen"`
	Mode              string          `yaml:"mode"`
	AllowedHosts      []string        `yaml:"allowed_hosts"`
	AllowStaticTokens bool            `yaml:"allow_static_tokens"`
	TLS               RemoteTLSConfig `yaml:"tls"`
}

// RemoteTLSConfig configures the remote listener's TLS credentials.
type RemoteTLSConfig struct {
	CertFile          string `yaml:"cert_file"`
	KeyFile           string `yaml:"key_file"`
	ClientCAFile      string `yaml:"client_ca_file"`
	RequireClientCert bool   `yaml:"require_client_cert"`
}

// LoadEngineYAML loads engine.yaml. A missing file leaves remote access disabled.
func (h Home) LoadEngineYAML() (EngineConfig, error) {
	path := filepath.Join(string(h), "engine.yaml")
	// Do not follow a replaced symlink or block if a FIFO occupies the path.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return EngineConfig{}, nil
	}
	if err != nil {
		return EngineConfig{}, fmt.Errorf("config: engine.yaml: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()

	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return EngineConfig{}, fmt.Errorf("config: engine.yaml: %w", err)
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return EngineConfig{}, errors.New("config: engine.yaml: not a regular file")
	}
	if int(info.Uid) != os.Geteuid() {
		return EngineConfig{}, errors.New("config: engine.yaml: must be owned by the current user")
	}
	if info.Mode&0o022 != 0 {
		return EngineConfig{}, errors.New("config: engine.yaml: group or world writable")
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxFileSize+1))
	if err != nil {
		return EngineConfig{}, fmt.Errorf("config: engine.yaml: %w", err)
	}
	if len(data) > MaxFileSize {
		return EngineConfig{}, fmt.Errorf("config: engine.yaml: larger than %d bytes", MaxFileSize)
	}

	var cfg EngineConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return EngineConfig{}, fmt.Errorf("config: engine.yaml: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return EngineConfig{}, errors.New("config: engine.yaml: expected a single YAML document")
	}
	if err := cfg.Admin.Remote.Validate(); err != nil {
		return EngineConfig{}, fmt.Errorf("config: engine.yaml: admin.remote: %w", err)
	}
	return cfg, nil
}

// Validate checks remote settings, including supplied settings when disabled.
func (cfg RemoteConfig) Validate() error {
	if cfg.Enabled || cfg.Listen != "" {
		addr, err := netip.ParseAddrPort(cfg.Listen)
		if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" {
			return errors.New("listen must be an explicit IP and nonzero numeric port")
		}
		if cfg.Mode == "vpn" && addr.Addr().Unmap().IsUnspecified() {
			return errors.New("listen must use a specific IP in vpn mode")
		}
	}
	switch cfg.Mode {
	case "vpn":
		if cfg.TLS != (RemoteTLSConfig{}) {
			return errors.New("tls settings require tls mode")
		}
	case "tls":
		if cfg.TLS.CertFile == "" || cfg.TLS.KeyFile == "" {
			return errors.New("tls mode requires tls.cert_file and tls.key_file")
		}
	case "":
		if cfg.Enabled {
			return errors.New("mode is required")
		}
	default:
		return errors.New("mode must be vpn or tls")
	}
	if (cfg.Enabled || cfg.AllowedHosts != nil) && len(cfg.AllowedHosts) == 0 {
		return errors.New("allowed_hosts must be non-empty")
	}
	for _, host := range cfg.AllowedHosts {
		if NormalizeRemoteHost(host) == "" {
			return errors.New("allowed_hosts must contain exact hostnames or IPs without ports or localhost names")
		}
	}
	if cfg.TLS.RequireClientCert && cfg.TLS.ClientCAFile == "" {
		return errors.New("tls.require_client_cert requires tls.client_ca_file")
	}
	// A CA without the switch would leave mTLS silently off.
	if cfg.TLS.ClientCAFile != "" && !cfg.TLS.RequireClientCert {
		return errors.New("tls.client_ca_file requires tls.require_client_cert: true")
	}
	return nil
}

// NormalizeRemoteHost folds a hostname or IP without a port for exact matching.
// Invalid inputs and localhost names return an empty string.
func NormalizeRemoteHost(host string) string {
	bracketed := strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]")
	if bracketed {
		host = host[1 : len(host)-1]
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" && (!bracketed || addr.Is6()) {
		return strings.ToLower(host)
	}
	if bracketed {
		return ""
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) == 0 || len(host) > 253 {
		return ""
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return ""
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return ""
			}
		}
	}
	host = strings.ToLower(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		host == "localhost.localdomain" || strings.HasSuffix(host, ".localhost.localdomain") {
		return ""
	}
	return host
}
