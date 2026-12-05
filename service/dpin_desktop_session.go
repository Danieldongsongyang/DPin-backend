package service

import (
	"net"
	"net/http"

	"github.com/QuantumNous/new-api/common"
)

const DPinDesktopSessionHeader = "X-DPin-Session"
const DPinDesktopSessionMode = "desktop-v1"

func DPinDesktopSessionRequested(request *http.Request) bool {
	values := request.Header.Values(DPinDesktopSessionHeader)
	return len(values) == 1 && values[0] == DPinDesktopSessionMode
}

func DPinDesktopSessionAllowed(request *http.Request) bool {
	// Existing HTTP deployments can opt in without changing the browser's authentication policy.
	if !common.SessionCookieSecure {
		return true
	}
	if request.TLS != nil {
		return true
	}
	// The same-host reverse proxy terminates TLS and replaces this header.
	// A direct request from the network cannot assert an encrypted transport.
	peer, _, err := net.SplitHostPort(request.RemoteAddr)
	forwarded := request.Header.Values("X-Forwarded-Proto")
	return err == nil && net.ParseIP(peer).IsLoopback() && len(forwarded) == 1 && forwarded[0] == "https"
}
