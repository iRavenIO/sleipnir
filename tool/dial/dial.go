// Package dial connects tools to computers of the public internet, and to no others. An address that a model or a page
// names may point into the network where the run lives, and there it could reach what trusts its neighbours.
package dial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// ErrRefused says that an address is not public. Nothing was sent.
var ErrRefused = errors.New("the address is not public")

// closed are the ranges that look public and are not, beside those that netip knows.
var closed = prefixes(
	"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24",
	"203.0.113.0/24", "240.0.0.0/4",
	"168.63.129.16/32", // a cloud answers its machines here
	// Forms of IPv6 that carry an address of IPv4, and ranges for special use.
	"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
)

// open6 is all of IPv6 that is given out to the public.
var open6 = netip.MustParsePrefix("2000::/3")

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// Public says whether an address belongs to the public internet.
func Public(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && !open6.Contains(ip) {
		return false
	}
	for _, p := range closed {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Dialer makes the connections. The zero value is ready.
type Dialer struct {
	// Lookup gives the addresses of a name. Nil is the resolver of the machine.
	Lookup func(ctx context.Context, name string) ([]netip.Addr, error)
}

var dialer = net.Dialer{Timeout: 10 * time.Second}

// DialContext resolves the name once and connects to an address that it has checked, so a name that changes its address
// in between gains nothing. If one address of a name is not public, the whole name is refused.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := d.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if !Public(ip) && !allowedForTest(ip, port) {
			return nil, fmt.Errorf("%w: %s", ErrRefused, host)
		}
	}
	err = fmt.Errorf("the name %s has no address", host)
	for _, ip := range ips {
		if testing.Testing() && !allowedForTest(ip, port) {
			return nil, errors.New("dial: a test reaches only what it allows")
		}
		var conn net.Conn
		if conn, err = dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, err
}

func (d *Dialer) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	if isNumber(host) {
		return nil, fmt.Errorf("%w: %s is a number in another form", ErrRefused, host)
	}
	if d.Lookup != nil {
		return d.Lookup(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// isNumber says whether a host is an address in a form such as 127.1, 0x7f000001 or 017700000001. Some resolvers read
// them. No public name ends in a number.
func isNumber(host string) bool {
	host = strings.TrimSuffix(host, ".")
	last := strings.ToLower(host[strings.LastIndexByte(host, '.')+1:])
	if hex, ok := strings.CutPrefix(last, "0x"); ok {
		return strings.Trim(hex, "0123456789abcdef") == ""
	}
	return strings.Trim(last, "0123456789") == ""
}

// Client gives a client for pages. It follows no redirect by itself and takes no proxy: a proxy would make the
// connection in its place, and then nothing would be checked.
func (d *Dialer) Client() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: d.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var forTest sync.Map

// AllowForTest lets the tests of a program reach one address, such as that of a server of httptest. Outside a test it
// panics.
func AllowForTest(t testing.TB, address string) {
	if !testing.Testing() {
		panic("dial: this is no test")
	}
	a := netip.MustParseAddrPort(address)
	forTest.Store(a, true)
	t.Cleanup(func() { forTest.Delete(a) })
}

func allowedForTest(ip netip.Addr, port string) bool {
	if !testing.Testing() {
		return false
	}
	a, err := netip.ParseAddrPort(net.JoinHostPort(ip.Unmap().String(), port))
	if err != nil {
		return false
	}
	_, ok := forTest.Load(a)
	return ok
}
