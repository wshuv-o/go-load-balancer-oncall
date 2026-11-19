package proxyproto

import (
	"bytes"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	cases := []struct{ src, dst string }{
		{"203.0.113.7:51234", "10.0.0.1:443"},
		{"[2001:db8::1]:40000", "[2001:db8::2]:8443"},
	}
	for _, c := range cases {
		src, dst := netip.MustParseAddrPort(c.src), netip.MustParseAddrPort(c.dst)
		h, err := Read(bytes.NewReader(Encode(src, dst)))
		if err != nil {
			t.Fatal(err)
		}
		if h.Local || h.Source != src || h.Dest != dst {
			t.Fatalf("got %+v, want %v -> %v", h, src, dst)
		}
	}
}

func TestLocalAndMixedFamilies(t *testing.T) {
	h, err := Read(bytes.NewReader(EncodeLocal()))
	if err != nil || !h.Local {
		t.Fatalf("LOCAL: %+v %v", h, err)
	}
	// Mixed families can't be encoded as PROXY; must degrade to LOCAL.
	b := Encode(netip.MustParseAddrPort("1.2.3.4:1"), netip.MustParseAddrPort("[::2]:2"))
	if h, _ := Read(bytes.NewReader(b)); !h.Local {
		t.Fatal("mixed families should encode LOCAL")
	}
	// IPv4-mapped IPv6 is unmapped to TCP4.
	b = Encode(netip.MustParseAddrPort("[::ffff:1.2.3.4]:1"), netip.MustParseAddrPort("5.6.7.8:2"))
	if b[13] != famTCP4 {
		t.Fatalf("family %#x, want TCP4", b[13])
	}
}

func TestRejectsGarbage(t *testing.T) {
	if _, err := Read(bytes.NewReader([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))); err != ErrNoHeader {
		t.Fatalf("got %v, want ErrNoHeader", err)
	}
	big := append(append([]byte(nil), Signature...), cmdProxy, famTCP4, 0xFF, 0xFF)
	if _, err := Read(bytes.NewReader(big)); err == nil {
		t.Fatal("oversized length accepted")
	}
	short := append(append([]byte(nil), Signature...), cmdProxy, famTCP4, 0, 4, 1, 2, 3, 4)
	if _, err := Read(bytes.NewReader(short)); err == nil {
		t.Fatal("short TCP4 block accepted")
	}
}

func FuzzRead(f *testing.F) {
	f.Add(Encode(netip.MustParseAddrPort("1.2.3.4:5"), netip.MustParseAddrPort("6.7.8.9:10")))
	f.Add(EncodeLocal())
	f.Add([]byte("garbage"))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = Read(io.LimitReader(bytes.NewReader(b), 4096))
	})
}

func TestListenerSetsRemoteAddrAndSkipsBadPeers(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var bad int
	l := &Listener{Listener: inner, HeaderTimeout: 200 * time.Millisecond, OnError: func(error) { bad++ }}
	defer l.Close()

	// A peer that never sends a header must not block the next one.
	silent, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()

	c, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	src := netip.MustParseAddrPort("198.51.100.9:4242")
	c.Write(append(Encode(src, netip.MustParseAddrPort("127.0.0.1:80")), []byte("hello")...))

	got, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	if got.RemoteAddr().String() != src.String() {
		t.Fatalf("RemoteAddr %v, want %v", got.RemoteAddr(), src)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(got, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("payload %q %v", buf, err)
	}
}
