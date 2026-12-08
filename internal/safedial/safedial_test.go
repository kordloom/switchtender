package safedial

import (
	"fmt"
	"strings"
	"testing"
)

// TestBlockedRefusesTheMetadataEndpoint pins the addresses an outbound request must never reach.
//
// 169.254.169.254 is the cloud metadata endpoint. A configurable URL that reaches it returns the
// instance's own credentials to whoever configured it, which turns a notification target or a secret
// source into a credential exfiltration channel. The check runs at the dial, after resolution, so a
// hostname that resolves to it later cannot pass a name check and then connect anyway.
func TestBlockedRefusesTheMetadataEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Name    string
		Address string
		Refused bool
	}{
		{Name: "aws and gcp metadata", Address: "169.254.169.254:80", Refused: true},
		{Name: "azure metadata", Address: "169.254.169.254:443", Refused: true},
		{Name: "link local v6", Address: "[fe80::1]:80", Refused: true},
		{Name: "unspecified v4", Address: "0.0.0.0:80", Refused: true},
		{Name: "unspecified v6", Address: "[::]:80", Refused: true},
		// An internal notification endpoint or secrets server is an ordinary deployment, so private
		// and loopback addresses stay reachable. Refusing them would break real installs to stop an
		// attack that private addresses do not enable.
		{Name: "private network", Address: "10.1.2.3:8080", Refused: false},
		{Name: "loopback", Address: "127.0.0.1:9000", Refused: false},
		{Name: "public", Address: "93.184.216.34:443", Refused: false},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			t.Parallel()
			err := Blocked(test.Address)
			if refused := err != nil; refused != test.Refused {
				t.Errorf("Blocked(%s) refused = %v, want %v (err %v)",
					test.Address, refused, test.Refused, err)
			}
		})
	}
}

// TestClientDoesNotFollowRedirects checks a redirect cannot turn a checked URL into an unchecked
// one, which is the other half of the same attack.
func TestClientDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	c := Client(0)
	if c.CheckRedirect == nil {
		t.Fatal("the client follows redirects, so a target can redirect to an address never checked")
	}
	if err := c.CheckRedirect(nil, nil); err == nil || !strings.Contains(err.Error(), "last response") {
		t.Errorf("CheckRedirect = %v, want the redirect refused", err)
	}
}

// TestBlockedRefusesNonLinkLocalMetadataEndpoints pins the metadata addresses that are not link-local.
//
// The link-local test covers 169.254.169.254, which is what most of these attacks want, but Alibaba
// answers on 100.100.100.200 and AWS serves an IPv6 metadata endpoint at fd00:ec2::254. Neither is
// link-local, so on those platforms a configured URL pointed at the metadata service was dialed while
// this package's own documentation said the endpoint was blocked. The private ranges stay allowed,
// because a secrets agent on the loopback and a git host inside the network are the reason this
// function is permissive there.
func TestBlockedRefusesNonLinkLocalMetadataEndpoints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Name    string
		Address string
		Want    bool
	}{
		{Name: "alibaba metadata", Address: "100.100.100.200:80", Want: true},
		{Name: "aws ipv6 metadata", Address: "[fd00:ec2::254]:80", Want: true},
		{Name: "link local metadata still blocked", Address: "169.254.169.254:80", Want: true},
		{Name: "ordinary carrier space allowed", Address: "100.64.0.1:443", Want: false},
		{Name: "private range still allowed", Address: "10.0.0.5:443", Want: false},
		{Name: "loopback still allowed", Address: "127.0.0.1:8200", Want: false},
	}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d %s", testNum, test.Name), func(t *testing.T) {
			t.Parallel()
			err := Blocked(test.Address)
			if got := err != nil; got != test.Want {
				t.Errorf("Blocked(%q) blocked = %v, want %v (err = %v)", test.Address, got, test.Want, err)
			}
		})
	}
}

// TestBlockedSeesThroughNAT64 pins the NAT64 forms of refused addresses. A NAT64 gateway connects to
// the IPv4 address in an address's last four bytes, so 64:ff9b::a9fe:a9fe reached the metadata
// service at 169.254.169.254 on an IPv6-only network while the plain address was refused.
func TestBlockedSeesThroughNAT64(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Address     string
		WantBlocked bool
		WantOffHost bool
	}{{ // Test 0: The metadata service through the well-known prefix.
		Address: "[64:ff9b::a9fe:a9fe]:80", WantBlocked: true, WantOffHost: true,
	}, { // Test 1: The Alibaba metadata service through the well-known prefix.
		Address: "[64:ff9b::6464:64c8]:80", WantBlocked: true, WantOffHost: true,
	}, { // Test 2: The metadata service through a local-use NAT64 prefix.
		Address: "[64:ff9b:1::a9fe:a9fe]:80", WantBlocked: true, WantOffHost: true,
	}, { // Test 3: Loopback through NAT64 is refused off host, as plain loopback is.
		Address: "[64:ff9b::7f00:1]:80", WantBlocked: false, WantOffHost: true,
	}, { // Test 4: A public address through NAT64 is dialed.
		Address: "[64:ff9b::8.8.8.8]:443", WantBlocked: false, WantOffHost: false,
	}, { // Test 5: An ordinary IPv6 address is untouched.
		Address: "[2001:db8::a9fe:a9fe]:443", WantBlocked: false, WantOffHost: false,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			if got := Blocked(test.Address) != nil; got != test.WantBlocked {
				t.Errorf("Blocked(%q) blocked = %v, want %v", test.Address, got, test.WantBlocked)
			}
			if got := BlockedOffHost(test.Address) != nil; got != test.WantOffHost {
				t.Errorf("BlockedOffHost(%q) blocked = %v, want %v", test.Address, got,
					test.WantOffHost)
			}
		})
	}
}
