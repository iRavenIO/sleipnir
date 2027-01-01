package dial

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
)

func TestPublic(t *testing.T) {
	for address, want := range map[string]bool{
		"1.1.1.1": true, "8.8.8.8": true, "172.32.0.1": true, "2606:4700:4700::1111": true, "2001:4860:4860::8888": true, "::ffff:8.8.8.8": true,
		"127.0.0.1": false, "127.9.9.9": false, "10.0.0.1": false, "172.16.0.1": false, "172.31.255.255": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.100.100.200": false, "192.0.0.192": false, "168.63.129.16": false, "0.0.0.0": false, "0.1.2.3": false,
		"224.0.0.1": false, "255.255.255.255": false, "240.0.0.1": false, "198.18.0.1": false,
		"::": false, "::1": false, "fe80::1": false, "fe80::1%en0": false, "2606:4700::1%en0": false, "fc00::1": false, "fd00:ec2::254": false, "ff02::1": false,
		"::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "::127.0.0.1": false, "64:ff9b::7f00:1": false, "64:ff9b:1::a00:1": false,
		"2002:7f00:1::": false, "2001:0:1::1": false, "2001:db8::1": false, "3fff::1": false,
	} {
		if Public(netip.MustParseAddr(address)) != want {
			t.Errorf("%s: %v", address, !want)
		}
	}
	if Public(netip.Addr{}) {
		t.Error("no address at all is public")
	}
}

func TestRefusedAtTheDial(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler()) // it listens on 127.0.0.1, and nobody has allowed it
	defer server.Close()
	at := url.URL{Host: server.Listener.Addr().String()}
	d := &Dialer{Lookup: func(_ context.Context, name string) ([]netip.Addr, error) {
		return map[string][]netip.Addr{
			"private.example": {netip.MustParseAddr("10.1.2.3")},
			"here.example":    {netip.MustParseAddr("127.0.0.1")},
			"mixed.example":   {netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("192.168.0.1")},
			"six.example":     {netip.MustParseAddr("::1")},
		}[name], nil
	}}
	for _, host := range []string{
		"127.0.0.1", "[::1]", "[::ffff:127.0.0.1]", "169.254.169.254", "private.example", "here.example", "mixed.example", "six.example",
		"2130706433", "0x7f000001", "0x7F.1", "127.1", "0177.0.0.1", "017700000001", "127.0.0.1.", "127.0.0x1", "1.2.3.4.5",
	} {
		resp, err := d.Client().Get("http://" + host + ":" + at.Port())
		if err == nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: got %v", host, err)
		}
	}
	// A test cannot reach the internet by accident.
	d.Lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	if _, err := d.DialContext(t.Context(), "tcp", "public.example:80"); err == nil || errors.Is(err, ErrRefused) {
		t.Errorf("got %v", err)
	}
	d.Lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, nil }
	if _, err := d.DialContext(t.Context(), "tcp", "empty.example:80"); err == nil {
		t.Error("a name without an address was reached")
	}
}

// The name is asked for once, and the connection goes to the address that was checked.
func TestAnAllowedAddress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer server.Close()
	AllowForTest(t, server.Listener.Addr().String())
	asked := 0
	d := &Dialer{Lookup: func(context.Context, string) ([]netip.Addr, error) {
		if asked++; asked > 1 {
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}}
	at := url.URL{Host: server.Listener.Addr().String()}
	resp, err := d.Client().Get("http://name.example:" + at.Port())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, _ := io.ReadAll(resp.Body); string(body) != "hello" || asked != 1 {
		t.Errorf("got %q after %d lookups", body, asked)
	}
}

func TestNumbersAndNames(t *testing.T) {
	for host, want := range map[string]bool{
		"example.org": false, "1.example": false, "0x.example": false, "3com": false, "x0x1": false, "xn--p1ai": false,
		"1": true, "a.1": true, "a.0x1f": true, "0x": true, "08": true, "": true,
	} {
		if isNumber(host) != want {
			t.Errorf("%q: %v", host, !want)
		}
	}
}
