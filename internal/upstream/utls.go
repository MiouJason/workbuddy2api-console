package upstream

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
)

// UTLSEnabled reports whether Chrome/BoringSSL uTLS ClientHello fingerprinting is
// enabled for outbound HTTPS connections. Enabled by default; set WB_UTLS=0 or
// WB_UTLS_PROFILE=golang to fall back to Go stdlib crypto/tls.
func UTLSEnabled() bool {
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("WB_UTLS"))); raw != "" {
		if raw == "0" || raw == "false" || raw == "off" || raw == "no" {
			return false
		}
	}
	if prof := strings.ToLower(strings.TrimSpace(os.Getenv("WB_UTLS_PROFILE"))); prof == "golang" || prof == "stdlib" || prof == "off" {
		return false
	}
	return true
}

// UTLSProfile returns the active uTLS fingerprint profile name.
func UTLSProfile() string {
	if !UTLSEnabled() {
		return "golang"
	}
	prof := strings.ToLower(strings.TrimSpace(os.Getenv("WB_UTLS_PROFILE")))
	if prof == "" {
		return "chrome"
	}
	return prof
}

func selectClientHelloID(profile string) utls.ClientHelloID {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "chrome120":
		return utls.HelloChrome_120
	case "chrome131":
		return utls.HelloChrome_131
	case "chrome133":
		return utls.HelloChrome_133
	case "firefox":
		return utls.HelloFirefox_Auto
	case "safari":
		return utls.HelloSafari_Auto
	default:
		return utls.HelloChrome_Auto
	}
}

// buildHTTP11UTLSSpec clones the selected browser ClientHelloSpec and forces
// ALPN strictly to ["http/1.1"] so outbound connections keep HTTP/1.1 framing
// and exact wire-case HTTP headers while carrying Chrome/BoringSSL TLS ClientHello.
func buildHTTP11UTLSSpec(profile string) (*utls.ClientHelloSpec, error) {
	id := selectClientHelloID(profile)
	spec, err := utls.UTLSIdToSpec(id)
	if err != nil {
		spec, err = utls.UTLSIdToSpec(utls.HelloChrome_120)
		if err != nil {
			return nil, fmt.Errorf("build uTLS spec: %w", err)
		}
	}
	hasALPN := false
	for _, ext := range spec.Extensions {
		if alpn, ok := ext.(*utls.ALPNExtension); ok {
			alpn.AlpnProtocols = []string{"http/1.1"}
			hasALPN = true
		}
	}
	if !hasALPN {
		spec.Extensions = append(spec.Extensions, &utls.ALPNExtension{
			AlpnProtocols: []string{"http/1.1"},
		})
	}
	return &spec, nil
}

type rawDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func dialUTLS(
	ctx context.Context,
	rawDial rawDialFunc,
	network, addr string,
	stdTLS *tls.Config,
	profile string,
) (net.Conn, error) {
	rawConn, err := rawDial(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		host = addr
	}

	ucfg := &utls.Config{
		ServerName: host,
		NextProtos: []string{"http/1.1"},
	}
	if stdTLS != nil {
		if stdTLS.ServerName != "" {
			ucfg.ServerName = stdTLS.ServerName
		}
		ucfg.InsecureSkipVerify = stdTLS.InsecureSkipVerify
		ucfg.RootCAs = stdTLS.RootCAs
		ucfg.MinVersion = stdTLS.MinVersion
	}

	spec, err := buildHTTP11UTLSSpec(profile)
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}

	uconn := utls.UClient(rawConn, ucfg, utls.HelloCustom)
	if err := uconn.ApplyPreset(spec); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("apply uTLS preset: %w", err)
	}

	hsCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		hsCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}
	if err := uconn.HandshakeContext(hsCtx); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return uconn, nil
}

// dialHTTPConnect establishes an HTTP CONNECT tunnel through an HTTP or HTTPS
// proxy so that uTLS can run directly inside the tunnel for HTTPS upstream URLs.
func dialHTTPConnect(ctx context.Context, baseDialer *net.Dialer, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	proxyHost := proxyURL.Host
	if _, _, err := net.SplitHostPort(proxyHost); err != nil {
		if strings.EqualFold(proxyURL.Scheme, "https") {
			proxyHost = net.JoinHostPort(proxyHost, "443")
		} else {
			proxyHost = net.JoinHostPort(proxyHost, "80")
		}
	}

	conn, err := baseDialer.DialContext(ctx, "tcp", proxyHost)
	if err != nil {
		return nil, fmt.Errorf("dial proxy %s: %w", proxyHost, err)
	}

	if strings.EqualFold(proxyURL.Scheme, "https") {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: proxyURL.Hostname()})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("tls handshake with https proxy %s: %w", proxyHost, err)
		}
		conn = tlsConn
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}

	var sb strings.Builder
	sb.WriteString("CONNECT ")
	sb.WriteString(targetAddr)
	sb.WriteString(" HTTP/1.1\r\nHost: ")
	sb.WriteString(targetAddr)
	sb.WriteString("\r\nProxy-Connection: Keep-Alive\r\n")
	if proxyURL.User != nil {
		user := proxyURL.User.Username()
		pass, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		sb.WriteString("Proxy-Authorization: Basic ")
		sb.WriteString(cred)
		sb.WriteString("\r\n")
	}
	sb.WriteString("\r\n")

	if _, err := conn.Write([]byte(sb.String())); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write CONNECT to proxy %s: %w", proxyHost, err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read CONNECT response from proxy %s: %w", proxyHost, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy %s rejected CONNECT (%s)", proxyHost, resp.Status)
	}
	return conn, nil
}
