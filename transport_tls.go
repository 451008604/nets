package nets

import (
	"crypto/tls"
	"log/slog"
	"net"
	"strconv"
	"strings"
)

// warnIfPlaintext flags a listener that accepts unencrypted traffic on an
// address other hosts can reach. Loopback-only and TLS listeners stay quiet.
func warnIfPlaintext(logger *slog.Logger, protocol string, conf ServerConf) {
	if conf.TLSCertPath != "" || isLoopbackHost(conf.Address) {
		return
	}
	logger.Warn("listening without TLS on a non-loopback address; traffic is not encrypted",
		"protocol", protocol, "address", net.JoinHostPort(conf.Address, strconv.Itoa(conf.Port)))
}

// isLoopbackHost reports whether host only accepts local connections.
// An empty host binds every interface, so it is not loopback.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Load once before listening. Each admitted connection performs its own bounded
// handshake in Open, so a stalled client cannot hold up the accept loop.
func loadStreamTLSConfig(conf ServerConf) (*tls.Config, error) {
	if conf.TLSCertPath == "" && conf.TLSKeyPath == "" {
		return nil, nil
	}
	certificate, err := tls.LoadX509KeyPair(conf.TLSCertPath, conf.TLSKeyPath)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}, nil
}
