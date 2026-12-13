package upstream

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	socks5Version         = 0x05
	socks5AuthNone        = 0x00
	socks5AuthUserPass    = 0x02
	socks5AuthNoAccept    = 0xFF
	socks5UserPassVersion = 0x01
	socks5CmdConnect      = 0x01
	socks5AtypIPv4        = 0x01
	socks5AtypDomain      = 0x03
	socks5AtypIPv6        = 0x04
)

// SOCKS5Dialer is a pure-stdlib RFC 1928 / RFC 1929 SOCKS5 client dialer.
// Supports socks5:// and socks5h:// (sending domain names via ATYP=0x03 for
// remote DNS resolution), with optional username/password authentication and
// full context deadline/cancellation support.
type SOCKS5Dialer struct {
	ProxyAddr string
	Username  string
	Password  string
	RemoteDNS bool
	Dialer    *net.Dialer
}

// ParseSOCKS5URL parses a socks5://, socks5h://, or socks:// proxy URL.
// Returns (dialer, true, nil) for SOCKS5 URLs, (nil, false, nil) for non-SOCKS5
// URLs (e.g. http/https), and an error for malformed SOCKS5 URLs.
func ParseSOCKS5URL(raw string) (*SOCKS5Dialer, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, false, nil
	}
	lower := strings.ToLower(s)
	var remoteDNS bool
	var rest string
	switch {
	case strings.HasPrefix(lower, "socks5h://"):
		remoteDNS = true
		rest = strings.TrimSpace(s[len("socks5h://"):])
	case strings.HasPrefix(lower, "socks5://"):
		rest = strings.TrimSpace(s[len("socks5://"):])
	case strings.HasPrefix(lower, "socks://"):
		rest = strings.TrimSpace(s[len("socks://"):])
	default:
		return nil, false, nil
	}
	rest = strings.TrimRight(rest, "/")
	if rest == "" {
		return nil, true, errors.New("socks5 proxy URL missing host")
	}

	var user, pass, hostPort string
	if atIdx := strings.LastIndex(rest, "@"); atIdx >= 0 {
		userInfo := rest[:atIdx]
		hostPort = rest[atIdx+1:]
		if colonIdx := strings.IndexByte(userInfo, ':'); colonIdx >= 0 {
			user = userInfo[:colonIdx]
			pass = userInfo[colonIdx+1:]
		} else {
			user = userInfo
		}
		if decUser, err := url.PathUnescape(user); err == nil {
			user = decUser
		}
		if decPass, err := url.PathUnescape(pass); err == nil {
			pass = decPass
		}
	} else {
		hostPort = rest
	}

	var host, port string
	if strings.HasPrefix(hostPort, "[") {
		h, p, err := net.SplitHostPort(hostPort)
		if err != nil {
			// Might be bracketed IPv6 without port like [::1]
			if strings.HasSuffix(hostPort, "]") && len(hostPort) > 2 {
				host = hostPort[1 : len(hostPort)-1]
			} else {
				return nil, true, fmt.Errorf("invalid socks5 proxy URL: %w", err)
			}
		} else {
			host, port = h, p
		}
	} else if strings.Contains(hostPort, ":") {
		h, p, err := net.SplitHostPort(hostPort)
		if err != nil {
			return nil, true, fmt.Errorf("invalid socks5 proxy URL: %w", err)
		}
		host, port = h, p
	} else {
		host = hostPort
	}

	host = strings.TrimSpace(host)
	if host == "" {
		return nil, true, errors.New("socks5 proxy URL missing host")
	}
	port = strings.TrimSpace(port)
	if port == "" {
		port = "1080"
	}
	if pNum, err := strconv.Atoi(port); err != nil || pNum < 1 || pNum > 65535 {
		return nil, true, fmt.Errorf("invalid socks5 proxy port %q", port)
	}
	if len(user) > 255 || len(pass) > 255 {
		return nil, true, errors.New("socks5 credentials exceed 255 bytes")
	}
	return &SOCKS5Dialer{
		ProxyAddr: net.JoinHostPort(host, port),
		Username:  user,
		Password:  pass,
		RemoteDNS: remoteDNS,
		Dialer: &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		},
	}, true, nil
}

// DialContext establishes a TCP tunnel through the SOCKS5 proxy to addr.
func (d *SOCKS5Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("socks5: unsupported network %q", network)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("socks5: invalid target address %q: %w", addr, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, fmt.Errorf("socks5: invalid target port %q", portStr)
	}

	baseDialer := d.Dialer
	if baseDialer == nil {
		baseDialer = &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}

	conn, err := baseDialer.DialContext(ctx, "tcp", d.ProxyAddr)
	if err != nil {
		return nil, fmt.Errorf("socks5: dial proxy %s: %w", d.ProxyAddr, err)
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		_ = conn.Close()
	})

	if err := d.handshake(conn, host, uint16(portNum)); err != nil {
		stopCancel()
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}

	if !stopCancel() {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (d *SOCKS5Dialer) handshake(conn net.Conn, host string, port uint16) error {
	// 1. Method greeting (RFC 1928 Section 3).
	hasAuth := d.Username != "" || d.Password != ""
	var greeting []byte
	if hasAuth {
		greeting = []byte{socks5Version, 2, socks5AuthNone, socks5AuthUserPass}
	} else {
		greeting = []byte{socks5Version, 1, socks5AuthNone}
	}
	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("socks5: write greeting: %w", err)
	}

	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return fmt.Errorf("socks5: read method response: %w", err)
	}
	if methodResp[0] != socks5Version {
		return fmt.Errorf("socks5: unexpected proxy version 0x%02x", methodResp[0])
	}

	switch methodResp[1] {
	case socks5AuthNone:
		// No authentication required.
	case socks5AuthUserPass:
		if !hasAuth {
			return errors.New("socks5: proxy requested username/password auth but none configured")
		}
		if err := d.authenticateUserPass(conn); err != nil {
			return err
		}
	case socks5AuthNoAccept:
		return errors.New("socks5: proxy rejected all offered authentication methods")
	default:
		return fmt.Errorf("socks5: unsupported auth method 0x%02x", methodResp[1])
	}

	// 2. CONNECT request (RFC 1928 Section 4).
	req := make([]byte, 0, 7+len(host))
	req = append(req, socks5Version, socks5CmdConnect, 0x00)

	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, socks5AtypIPv4)
			req = append(req, ip4...)
		} else {
			req = append(req, socks5AtypIPv6)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return fmt.Errorf("socks5: invalid domain length %d", len(host))
		}
		req = append(req, socks5AtypDomain, byte(len(host)))
		req = append(req, host...)
	}

	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], port)
	req = append(req, portBuf[:]...)

	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("socks5: write connect request: %w", err)
	}

	// 3. CONNECT reply (RFC 1928 Section 6).
	var header [4]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return fmt.Errorf("socks5: read connect reply: %w", err)
	}
	if header[0] != socks5Version {
		return fmt.Errorf("socks5: unexpected reply version 0x%02x", header[0])
	}
	if header[1] != 0x00 {
		return fmt.Errorf("socks5: connect failed: %s (0x%02x)", socks5ReplyMessage(header[1]), header[1])
	}

	var discardLen int
	switch header[3] {
	case socks5AtypIPv4:
		discardLen = 4 + 2
	case socks5AtypIPv6:
		discardLen = 16 + 2
	case socks5AtypDomain:
		var lenBuf [1]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return fmt.Errorf("socks5: read bound domain length: %w", err)
		}
		discardLen = int(lenBuf[0]) + 2
	default:
		return fmt.Errorf("socks5: unsupported reply ATYP 0x%02x", header[3])
	}
	if discardLen > 0 {
		buf := make([]byte, discardLen)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return fmt.Errorf("socks5: read bound address: %w", err)
		}
	}
	return nil
}

func (d *SOCKS5Dialer) authenticateUserPass(conn net.Conn) error {
	if len(d.Username) > 255 || len(d.Password) > 255 {
		return errors.New("socks5: username/password exceeds 255 bytes")
	}
	buf := make([]byte, 0, 3+len(d.Username)+len(d.Password))
	buf = append(buf, socks5UserPassVersion, byte(len(d.Username)))
	buf = append(buf, d.Username...)
	buf = append(buf, byte(len(d.Password)))
	buf = append(buf, d.Password...)

	if _, err := conn.Write(buf); err != nil {
		return fmt.Errorf("socks5: write auth request: %w", err)
	}

	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return fmt.Errorf("socks5: read auth response: %w", err)
	}
	if resp[0] != socks5UserPassVersion {
		return fmt.Errorf("socks5: unexpected auth subnegotiation version 0x%02x", resp[0])
	}
	if resp[1] != 0x00 {
		return fmt.Errorf("socks5: username/password authentication failed (status 0x%02x)", resp[1])
	}
	return nil
}

func socks5ReplyMessage(code byte) string {
	switch code {
	case 0x01:
		return "general SOCKS server failure"
	case 0x02:
		return "connection not allowed by ruleset"
	case 0x03:
		return "network unreachable"
	case 0x04:
		return "host unreachable"
	case 0x05:
		return "connection refused"
	case 0x06:
		return "TTL expired"
	case 0x07:
		return "command not supported"
	case 0x08:
		return "address type not supported"
	default:
		return "unknown error"
	}
}
