package admin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

func TestHostAllowlistMatchesOnlyExactValidAuthorities(t *testing.T) {
	allowed := HostAllowlist([]string{"Allowed.", "2001:db8::5", "[2001:db8::6]", "192.0.2.1"})
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"allowed", true}, {"ALLOWED.:443", true}, {"[2001:DB8::5]:443", true},
		{"[2001:db8::5]", true}, {"[2001:db8::6]:443", true}, {"192.0.2.1:8443", true},
		{"evil.com", false}, {"allowed.evil.com", false}, {"allowed:bad", false},
		{"allowed:", false}, {"allowed:65536", false}, {"allowed:+443", false},
		{"allowed@evil.com", false}, {"evil.com@allowed", false},
		{"allowed:443@evil.com", false}, {"allowed/extra", false},
		{"[allowed]:443", false}, {"[[2001:db8::5]]", false}, {"2001:db8::5", false}, {"allowed..", false},
		{"localhost", false}, {"127.0.0.1", false}, {"[::1]", false},
		{" allowed", false}, {"", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			if got := allowed(tc.host); got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
}

func TestVPNRequiresAddressOnAnUpVPNInterface(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.10")
	for _, tc := range []struct {
		name  string
		flags net.Flags
		addr  string
		want  bool
	}{
		{"eth0", net.FlagUp, "192.0.2.10/24", false},
		{"tailscale0", 0, "192.0.2.10/32", false},
		{"wg0", net.FlagUp, "192.0.2.11/24", false},
		{"wg0", net.FlagUp, "192.0.2.10/24", true},
		{"tailscale0", net.FlagUp, "192.0.2.10/32", true},
	} {
		lookup := func() ([]net.Interface, error) {
			return []net.Interface{{Name: tc.name, Flags: tc.flags}}, nil
		}
		addrs := func(*net.Interface) ([]net.Addr, error) {
			local, subnet, err := net.ParseCIDR(tc.addr)
			if err != nil {
				t.Fatal(err)
			}
			subnet.IP = local
			return []net.Addr{subnet}, nil
		}
		if err := checkVPNInterface(ip, lookup, addrs); (err == nil) != tc.want {
			t.Errorf("%s %s %s: got %v, want success %t", tc.name, tc.flags, tc.addr, err, tc.want)
		}
	}
}

func TestListenRemoteVPNRefusesNonVPNInterface(t *testing.T) {
	cfg := config.RemoteConfig{
		Enabled: true, Mode: "vpn", Listen: "127.0.0.1:8443", AllowedHosts: []string{"admin.example"},
	}
	interfaces := func() ([]net.Interface, error) {
		return []net.Interface{{Name: "lo", Flags: net.FlagUp | net.FlagLoopback}}, nil
	}
	addrs := func(*net.Interface) ([]net.Addr, error) {
		return []net.Addr{&net.IPAddr{IP: net.IPv4(127, 0, 0, 1)}}, nil
	}
	listener, err := listenRemote(cfg, net.Listen, interfaces, addrs)
	if err == nil {
		listener.Close()
		t.Fatal("listener opened on a non-VPN interface")
	}
	if !strings.Contains(err.Error(), "up tailscale or wg") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestListenRemoteRefusesDisabledConfiguration(t *testing.T) {
	listener, err := ListenRemote(config.RemoteConfig{})
	if err == nil {
		listener.Close()
		t.Fatal("disabled listener opened")
	}
}

var remoteCertTime = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)

type remoteTestCert struct {
	certPEM []byte
	keyPEM  []byte
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
}

func issueRemoteTestCert(t *testing.T, name string, issuer *remoteTestCert, use x509.ExtKeyUsage) remoteTestCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{name},
		NotBefore: remoteCertTime, NotAfter: remoteCertTime.AddDate(100, 0, 0),
		BasicConstraintsValid: true,
	}
	if issuer == nil {
		tmpl.IsCA = true
		tmpl.KeyUsage = x509.KeyUsageCertSign
		issuer = &remoteTestCert{cert: tmpl, key: key}
	} else {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{use}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer.cert, &key.PublicKey, issuer.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return remoteTestCert{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		cert:    cert, key: key,
	}
}

func writeRemoteTestFile(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type remotePipeListener struct {
	conn net.Conn
}

func (l remotePipeListener) Accept() (net.Conn, error) { return l.conn, nil }
func (l remotePipeListener) Close() error              { return l.conn.Close() }
func (l remotePipeListener) Addr() net.Addr            { return l.conn.LocalAddr() }

func TestListenRemoteTLSHandshakesEnforceVersionAndClientCA(t *testing.T) {
	dir := t.TempDir()
	ca := issueRemoteTestCert(t, "trusted.example", nil, 0)
	foreignCA := issueRemoteTestCert(t, "foreign.example", nil, 0)
	server := issueRemoteTestCert(t, "admin.example", &ca, x509.ExtKeyUsageServerAuth)
	validClient := issueRemoteTestCert(t, "device.example", &ca, x509.ExtKeyUsageClientAuth)
	foreignClient := issueRemoteTestCert(t, "device.example", &foreignCA, x509.ExtKeyUsageClientAuth)

	cfg := config.RemoteConfig{
		Enabled: true, Mode: "tls", AllowedHosts: []string{"admin.example"},
		TLS: config.RemoteTLSConfig{
			CertFile:     writeRemoteTestFile(t, filepath.Join(dir, "server.pem"), server.certPEM),
			KeyFile:      writeRemoteTestFile(t, filepath.Join(dir, "server-key.pem"), server.keyPEM),
			ClientCAFile: writeRemoteTestFile(t, filepath.Join(dir, "ca.pem"), ca.certPEM),
		},
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	caFile := cfg.TLS.ClientCAFile

	for _, tc := range []struct {
		name          string
		maxVersion    uint16
		requireClient bool
		client        *remoteTestCert
		serverError   string
		protocol      string
	}{
		{"TLS 1.2 refused", tls.VersionTLS12, false, nil, "unsupported versions", "h2"},
		{"no client certificate refused", tls.VersionTLS13, true, nil, "didn't provide a certificate", "h2"},
		{"foreign CA refused", tls.VersionTLS13, true, &foreignClient, "unknown authority", "h2"},
		{"valid certificate accepted", tls.VersionTLS13, true, &validClient, "", "h2"},
		{"TLS without client certificate accepted", tls.VersionTLS13, false, nil, "", "http/1.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.Listen = "127.0.0.1:8443"
			cfg.TLS.RequireClientCert = tc.requireClient
			// A CA without require_client_cert is a config error, not mTLS-off.
			cfg.TLS.ClientCAFile = ""
			if tc.requireClient {
				cfg.TLS.ClientCAFile = caFile
			}
			clientCfg := &tls.Config{
				RootCAs: roots, MaxVersion: tc.maxVersion, ServerName: "admin.example",
				NextProtos: []string{tc.protocol}, Time: func() time.Time { return remoteCertTime },
			}
			if tc.client != nil {
				pair, err := tls.X509KeyPair(tc.client.certPEM, tc.client.keyPEM)
				if err != nil {
					t.Fatal(err)
				}
				// Force presentation even when the server advertises a different CA.
				clientCfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &pair, nil
				}
			}

			synctest.Test(t, func(t *testing.T) {
				serverConn, clientConn := net.Pipe()
				defer serverConn.Close()
				defer clientConn.Close()
				listen := func(network, address string) (net.Listener, error) {
					if network != "tcp" || address != cfg.Listen {
						t.Fatalf("unexpected bind: %s %s", network, address)
					}
					return remotePipeListener{conn: serverConn}, nil
				}
				listener, err := listenRemote(cfg, listen, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				server := make(chan error, 1)
				go func() {
					defer serverConn.Close()
					conn, err := listener.Accept()
					if err == nil {
						err = conn.(*tls.Conn).Handshake()
					}
					server <- err
				}()
				client := tls.Client(clientConn, clientCfg)
				clientErr := client.Handshake()
				if clientErr == nil && tc.serverError != "" {
					// A TLS 1.3 client may finish before it receives the server's alert.
					var buf [1]byte
					_, clientErr = client.Read(buf[:])
				}
				serverErr := <-server
				if tc.serverError != "" {
					if serverErr == nil || !strings.Contains(serverErr.Error(), tc.serverError) {
						t.Fatalf("server error = %v, want %q (client: %v)", serverErr, tc.serverError, clientErr)
					}
					return
				}
				if clientErr != nil || serverErr != nil {
					t.Fatalf("handshake failed: client %v, server %v", clientErr, serverErr)
				}
				if state := client.ConnectionState(); state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != tc.protocol {
					t.Fatalf("negotiated TLS %#x and %q", state.Version, state.NegotiatedProtocol)
				}
			})
		})
	}
}

func TestListenRemoteTLSRejectsUnsafePrivateKeyFiles(t *testing.T) {
	for _, kind := range []string{"group readable", "world readable", "symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			cert := issueRemoteTestCert(t, "admin.example", nil, 0)
			key := writeRemoteTestFile(t, filepath.Join(dir, "key.pem"), cert.keyPEM)
			switch kind {
			case "symlink":
				target := key
				key = filepath.Join(dir, "link.pem")
				if err := os.Symlink(target, key); err != nil {
					t.Fatal(err)
				}
			case "directory":
				key = dir
			default:
				mode := os.FileMode(0o604)
				if kind == "group readable" {
					mode = 0o640
				}
				if err := os.Chmod(key, mode); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.RemoteConfig{
				Enabled: true, Mode: "tls", Listen: "127.0.0.1:8443", AllowedHosts: []string{"admin.example"},
				TLS: config.RemoteTLSConfig{
					CertFile: writeRemoteTestFile(t, filepath.Join(dir, "cert.pem"), cert.certPEM),
					KeyFile:  key,
				},
			}
			listener, err := ListenRemote(cfg)
			if err == nil {
				listener.Close()
				t.Fatal("listener accepted unsafe private key file")
			}
			if !strings.Contains(err.Error(), "tls.key_file") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestListenRemoteTLS_CertAndClientCAFilesGetTheSameDescriptorChecks(t *testing.T) {
	ca := issueRemoteTestCert(t, "trusted.example", nil, 0)
	server := issueRemoteTestCert(t, "admin.example", &ca, x509.ExtKeyUsageServerAuth)
	for _, target := range []string{"cert_file", "client_ca_file"} {
		for _, kind := range []string{"symlink", "directory", "group writable", "world writable", "world readable ok"} {
			t.Run(target+"/"+kind, func(t *testing.T) {
				dir := t.TempDir()
				cfg := config.RemoteConfig{
					Enabled: true, Mode: "tls", Listen: "127.0.0.1:8443", AllowedHosts: []string{"admin.example"},
					TLS: config.RemoteTLSConfig{
						CertFile:          writeRemoteTestFile(t, filepath.Join(dir, "cert.pem"), server.certPEM),
						KeyFile:           writeRemoteTestFile(t, filepath.Join(dir, "key.pem"), server.keyPEM),
						ClientCAFile:      writeRemoteTestFile(t, filepath.Join(dir, "ca.pem"), ca.certPEM),
						RequireClientCert: true,
					},
				}
				path := &cfg.TLS.CertFile
				if target == "client_ca_file" {
					path = &cfg.TLS.ClientCAFile
				}
				switch kind {
				case "symlink":
					link := filepath.Join(dir, "link.pem")
					if err := os.Symlink(*path, link); err != nil {
						t.Fatal(err)
					}
					*path = link
				case "directory":
					*path = dir
				case "group writable":
					_ = os.Chmod(*path, 0o620)
				case "world writable":
					_ = os.Chmod(*path, 0o602)
				case "world readable ok":
					_ = os.Chmod(*path, 0o644)
				}
				l, err := ListenRemote(cfg)
				if kind == "world readable ok" {
					if err != nil {
						t.Fatalf("public read must be allowed: %v", err)
					}
					l.Close()
					return
				}
				if err == nil {
					l.Close()
					t.Fatal("accepted an unsafe file")
				}
				if !strings.Contains(err.Error(), "tls."+target) {
					t.Fatalf("error does not name the file: %v", err)
				}
			})
		}
	}
}
