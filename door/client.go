package door

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"
)

// errPublic is the refusal of the guard in dial.
var errPublic = errors.New("door: a test may only dial the machine itself")

var dialer = &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}

// dial is the only way out of this package. In a test build, of any package, it refuses every address that is not the
// machine itself, before a name is looked up. So no test can reach a real model, whatever its settings say.
func dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if testing.Testing() && !isLocal(addr) {
		return nil, fmt.Errorf("%w, not %s", errPublic, addr)
	}
	return dialer.DialContext(ctx, network, addr)
}

func isLocal(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// client is shared by all doors. A door takes no client of its own, because that would be a way around dial.
var client = &http.Client{
	Transport: newTransport(),
	// A redirect would carry the key to another address.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func newTransport() *http.Transport {
	t := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         dial,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	if testing.Testing() {
		// A proxy on this machine would be a way out.
		t.Proxy = nil
	}
	return t
}
