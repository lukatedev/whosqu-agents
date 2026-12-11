package admin

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"golang.org/x/sys/unix"
)

// ListenRemote opens an enabled, validated VPN or TLS listener.
func ListenRemote(cfg config.RemoteConfig) (net.Listener, error) {
	return listenRemote(cfg, net.Listen, net.Interfaces, (*net.Interface).Addrs)
}

func listenRemote(cfg config.RemoteConfig, listen func(string, string) (net.Listener, error), interfaces func() ([]net.Interface, error), addrs func(*net.Interface) ([]net.Addr, error)) (net.Listener, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("admin: remote: %w", err)
	}
	if !cfg.Enabled {
		return nil, errors.New("admin: remote listener is disabled")
	}
	if cfg.Mode == "vpn" {
		addr := netip.MustParseAddrPort(cfg.Listen)
		if err := checkVPNInterface(addr.Addr(), interfaces, addrs); err != nil {
			return nil, err
		}
		return listen("tcp", cfg.Listen)
	}

	tlsCfg, err := remoteTLS(cfg.TLS)
	if err != nil {
		return nil, err
	}
	listener, err := listen("tcp", cfg.Listen)
	if err != nil {
		return nil, err
	}
	return tls.NewListener(listener, tlsCfg), nil
}

func checkVPNInterface(ip netip.Addr, interfaces func() ([]net.Interface, error), addrs func(*net.Interface) ([]net.Addr, error)) error {
	ifaces, err := interfaces()
	if err != nil {
		return fmt.Errorf("admin: list VPN interfaces: %w", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || !(strings.HasPrefix(iface.Name, "tailscale") || strings.HasPrefix(iface.Name, "wg")) {
			continue
		}
		addresses, err := addrs(&iface)
		if err != nil {
			return fmt.Errorf("admin: read VPN interface addresses: %w", err)
		}
		for _, addr := range addresses {
			var address net.IP
			switch a := addr.(type) {
			case *net.IPNet:
				address = a.IP
			case *net.IPAddr:
				address = a.IP
			}
			if local, ok := netip.AddrFromSlice(address); ok && local.Unmap() == ip.Unmap() {
				return nil
			}
		}
	}
	return errors.New("admin: remote listen IP must be assigned to an up tailscale or wg interface")
}

func remoteTLS(cfg config.RemoteTLSConfig) (*tls.Config, error) {
	key, err := readRemoteFile(cfg.KeyFile, false)
	if err != nil {
		return nil, fmt.Errorf("admin: remote tls.key_file: %w", err)
	}
	defer clear(key)
	cert, err := readRemoteFile(cfg.CertFile, true)
	if err != nil {
		return nil, fmt.Errorf("admin: remote tls.cert_file: %w", err)
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, fmt.Errorf("admin: remote TLS certificate and key: %w", err)
	}
	result := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
		Certificates: []tls.Certificate{pair},
	}
	if cfg.RequireClientCert {
		pem, err := readRemoteFile(cfg.ClientCAFile, true)
		if err != nil {
			return nil, fmt.Errorf("admin: remote tls.client_ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("admin: remote tls.client_ca_file contains no valid certificates")
		}
		result.ClientAuth = tls.RequireAndVerifyClientCert
		result.ClientCAs = pool
	}
	return result, nil
}

// readRemoteFile reads a TLS file after checking the descriptor itself: not a
// symlink, a regular file, owned by the daemon's user or root and not writable
// by group or other (a swapped certificate or CA would defeat the listener).
// The private key must also be unreadable by group and other; certificates and
// CAs are public, so reading is allowed.
func readRemoteFile(path string, publicRead bool) ([]byte, error) {
	// Check and read the same descriptor so a path replacement cannot bypass the checks.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("must be a regular file")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || (int(st.Uid) != os.Geteuid() && st.Uid != 0) {
		return nil, errors.New("must be owned by the daemon user or root")
	}
	if publicRead {
		if info.Mode().Perm()&0o022 != 0 {
			return nil, errors.New("must not be writable by group or other")
		}
	} else if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("must be a regular file with no group or other permissions")
	}
	return io.ReadAll(f)
}

// HostAllowlist returns a predicate for exact HTTP Host authority matching.
func HostAllowlist(hosts []string) func(hostHeader string) bool {
	allowed := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		if normalized := config.NormalizeRemoteHost(host); normalized != "" {
			allowed[normalized] = true
		}
	}
	return func(header string) bool {
		return allowed[remoteHeaderHost(header)]
	}
}

func remoteHeaderHost(header string) string {
	host := header
	if strings.HasPrefix(header, "[") && strings.HasSuffix(header, "]") {
		host = header[1 : len(header)-1]
	} else if strings.Contains(header, ":") {
		var port string
		var err error
		host, port, err = net.SplitHostPort(header)
		if err != nil {
			return ""
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return ""
		}
	}
	if strings.HasPrefix(header, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return ""
		}
	}
	return config.NormalizeRemoteHost(host)
}
