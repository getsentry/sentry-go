package sentry

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// isLocalhostRequest reports whether r was served from the developer's own
// machine. It mimics Relay's localhost filter.
func isLocalhostRequest(r *http.Request) bool {
	return isLoopbackIP(clientIP(r)) ||
		isLocalHost(r.Host) ||
		isLocalHost(r.Header.Get("X-Forwarded-Host"))
}

func isLoopbackIP(ip string) bool {
	return ip == "127.0.0.1" || ip == "::1"
}

func isLocalHost(hostport string) bool {
	host := (&url.URL{Host: hostport}).Hostname()
	return isLoopbackIP(host) || host == "localhost" ||
		strings.HasSuffix(host, ".localhost")
}

// clientIP returns the address of the client that sent r. Forwarding headers
// win over the socket address, because a reverse proxy on the same host
// connects over loopback.
func clientIP(r *http.Request) string {
	ip := r.Header.Get("X-Forwarded-For")
	if ip == "" {
		ip = r.Header.Get("X-Real-Ip")
	}
	if ip == "" {
		ip, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	ip, _, _ = strings.Cut(ip, ",")
	return strings.Trim(strings.TrimSpace(ip), "[]")
}
