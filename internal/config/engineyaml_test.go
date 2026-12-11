package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadEngineYAMLMissingDisablesRemote(t *testing.T) {
	cfg, err := Home(t.TempDir()).LoadEngineYAML()
	if err != nil || cfg.Admin.Remote.Enabled {
		t.Fatalf("got %+v, %v", cfg, err)
	}
}

func TestLoadEngineYAMLLoadsRemoteWithStaticTokensOffByDefault(t *testing.T) {
	home := Home(t.TempDir())
	path := filepath.Join(string(home), "engine.yaml")
	err := os.WriteFile(path, []byte("admin:\n  remote: {enabled: true, listen: '[fd00::1]:8443', mode: vpn, allowed_hosts: [admin.example]}\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := home.LoadEngineYAML()
	r := cfg.Admin.Remote
	if err != nil || !r.Enabled || r.AllowStaticTokens || r.Listen != "[fd00::1]:8443" ||
		r.Mode != "vpn" || len(r.AllowedHosts) != 1 || r.AllowedHosts[0] != "admin.example" {
		t.Fatalf("got %+v, %v", r, err)
	}
}

func TestLoadEngineYAMLRejectsInvalidRemoteSettingsEvenWhenDisabled(t *testing.T) {
	for _, tc := range []struct{ name, fields, field string }{
		{"unknown", "enabled: false, typo: true", "field typo"},
		{"hostname listener", "enabled: false, listen: 'admin.example:443'", "listen"},
		{"missing port", "listen: 192.0.2.1", "listen"},
		{"zero port", "listen: '192.0.2.1:0'", "listen"},
		{"invalid mode", "mode: http", "mode"},
		{"unspecified vpn", "mode: vpn, listen: '0.0.0.0:443'", "listen"},
		{"missing hosts", "enabled: true, mode: vpn, listen: '192.0.2.1:443'", "allowed_hosts"},
		{"empty hosts", "allowed_hosts: []", "allowed_hosts"},
		{"wildcard", "allowed_hosts: ['*.example']", "allowed_hosts"},
		{"host port", "allowed_hosts: ['admin.example:443']", "allowed_hosts"},
		{"loopback name", "allowed_hosts: [foo.LOCALHOST.]", "allowed_hosts"},
		{"TLS settings in VPN mode", "mode: vpn, tls: {require_client_cert: true, client_ca_file: ca.pem}", "tls settings"},
		{"missing key", "mode: tls, tls: {cert_file: cert.pem}", "key_file"},
		{"missing CA", "tls: {require_client_cert: true}", "client_ca_file"},
		{"CA without require_client_cert", "mode: tls, tls: {cert_file: c.pem, key_file: k.pem, client_ca_file: ca.pem}", "require_client_cert"},
		{"extra document", "enabled: false}\n---\nadmin: {}\n#", "document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := Home(t.TempDir())
			yaml := "admin:\n  remote: {" + tc.fields + "}\n"
			if err := os.WriteFile(filepath.Join(string(home), "engine.yaml"), []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := home.LoadEngineYAML(); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("expected error mentioning %s, got %v", tc.field, err)
			}
		})
	}
}

func TestLoadEngineYAMLRejectsUnsafeFiles(t *testing.T) {
	for _, kind := range []string{"group writable", "world writable", "symlink", "dangling symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			home := Home(t.TempDir())
			path := filepath.Join(string(home), "engine.yaml")
			var err error
			switch kind {
			case "symlink", "dangling symlink":
				target := filepath.Join(string(home), "target")
				if kind == "symlink" {
					if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				err = os.Symlink(target, path)
			case "directory":
				err = os.Mkdir(path, 0o700)
			default:
				if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				mode := os.FileMode(0o602)
				if kind == "group writable" {
					mode = 0o620
				}
				err = os.Chmod(path, mode)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := home.LoadEngineYAML(); err == nil {
				t.Fatal("unsafe engine.yaml accepted")
			}
		})
	}
}
