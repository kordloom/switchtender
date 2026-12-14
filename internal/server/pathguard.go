package server

import (
	"net/http"
	"net/url"
	"strings"

	"go.uber.org/zap"
)

// hostSegment marks the one segment of a slashHostRoutes entry whose value may carry an encoded
// slash.
const hostSegment = "{host}"

// slashHostRoutes lists the only routes whose path may carry an encoded slash, and the one segment
// in each that may carry it. A host name is free text from an inventory, so "infra/network" is a
// real host, and these pages and reads address a host by name in the path.
//
// The inventory fact routes, /v1/inventories/{id}/facts/{host}, are left out on purpose. The fact
// cache refuses a host name holding a slash, so no cached host ever needs one there, and the host is
// the last segment of that path: a value like "x/auth/saml/acs" would hand the gate's suffix checks
// a path ending the way a different route ends. Every route here keeps a fixed literal after the
// host, or is a public UI page the gate never classifies by suffix.
var slashHostRoutes = [][]string{
	{"ui", "hosts", hostSegment},
	{"v1", "hosts", hostSegment, "runs"},
	{"v1", "hosts", hostSegment, "facts"},
}

// requestPathGuard refuses a request whose escaped path spells a separator or a dot segment in
// percent-encoded form, before anything routes it.
//
// The mux matches the escaped path and decodes each segment into its path values, while the auth
// gate and the middleware under it read the decoded r.URL.Path. An encoded slash or dot segment is
// where those two readings part: /v1/hosts/a%2F..%2Fb/runs is one host segment to the mux and a
// traversal to anything reading the decoded path, so the gate could classify a request by a path
// the mux never served. This guard closes that by refusing every encoded slash outside the host
// segment of slashHostRoutes, every encoded dot segment, and every encoded backslash or NUL. What
// passes decodes into the same segments the mux matched, so the gate and the mux read one route.
// The only exception is the host segment of a table route, whose fixed literals on either side keep
// every prefix and suffix check the gate makes on the route the mux chose, and whose host value is
// itself refused when it holds an empty or dot segment.
func requestPathGuard(log *zap.Logger, next http.Handler) http.Handler {
	if log == nil {
		panic("server: requestPathGuard: logger required")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reason := encodedPathProblem(r.URL.EscapedPath()); reason != "" {
			respondError(w, log, http.StatusBadRequest, "the request path "+reason)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// encodedPathProblem describes why an escaped request path is refused, or returns the empty string
// when it is acceptable. A path with no percent escape has nothing encoded to disagree about and
// is passed at once.
func encodedPathProblem(escaped string) string {
	if !strings.Contains(escaped, "%") || !strings.HasPrefix(escaped, "/") {
		return ""
	}
	segments := strings.Split(escaped[1:], "/")
	decoded := make([]string, len(segments))
	for i, seg := range segments {
		dec, err := url.PathUnescape(seg)
		if err != nil {
			return "holds a malformed percent escape"
		}
		if strings.ContainsAny(dec, "\\\x00") {
			return "holds an encoded backslash or NUL"
		}
		if dec != seg && (dec == "." || dec == "..") {
			return "holds an encoded dot segment"
		}
		decoded[i] = dec
	}
	host := slashHostIndex(decoded)
	for i, dec := range decoded {
		if !strings.Contains(dec, "/") {
			continue
		}
		if i != host {
			return "holds an encoded slash"
		}
		if !cleanHostName(dec) {
			return "holds a host name with an empty or dot segment"
		}
	}
	return ""
}

// slashHostIndex returns the index of the host segment when decoded matches a route in
// slashHostRoutes, or -1 when it matches none.
func slashHostIndex(decoded []string) int {
	for _, route := range slashHostRoutes {
		if len(route) != len(decoded) {
			continue
		}
		host := -1
		for i, want := range route {
			if want == hostSegment {
				host = i
				continue
			}
			if decoded[i] != want {
				host = -1
				break
			}
		}
		if host >= 0 {
			return host
		}
	}
	return -1
}

// cleanHostName reports whether every slash-separated part of a host name is non-empty and not a
// dot segment, so the decoded path holding it is already clean and no path cleaner collapses it.
func cleanHostName(host string) bool {
	for part := range strings.SplitSeq(host, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
