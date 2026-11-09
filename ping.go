package main

import (
	"net/http"
	"strings"
)

// defaultMessagesURL is kept only so old configs still parse; keepalive no
// longer loops back over HTTP.
const defaultMessagesURL = "http://127.0.0.1:8317/v1/messages"

// clientCredentialHeaders carry the client's CPA key. host.model.execute
// runs inside CPA with the pinned account's own credential, so they are
// dropped instead of being forwarded.
var clientCredentialHeaders = map[string]bool{
	"Authorization": true,
	"X-Api-Key":     true,
}

var hopByHopHeaders = map[string]bool{
	"Accept-Encoding":     true,
	"Connection":          true,
	"Content-Length":      true,
	"Host":                true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailers":            true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

func normalizeMessagesURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultMessagesURL
	}
	if strings.HasPrefix(raw, "/") {
		return "http://127.0.0.1:8317" + raw
	}
	return raw
}

func copyPingHeaders(headers http.Header) http.Header {
	out := withKeepaliveHeader(nil)
	for key, values := range headers {
		if hopByHopHeaders[http.CanonicalHeaderKey(key)] {
			continue
		}
		if strings.EqualFold(key, keepaliveHeaderKey) || clientCredentialHeaders[http.CanonicalHeaderKey(key)] {
			continue
		}
		out[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	out.Set(keepaliveHeaderKey, keepaliveHeaderVal)
	if out.Get("Content-Type") == "" {
		out.Set("Content-Type", "application/json")
	}
	return out
}
