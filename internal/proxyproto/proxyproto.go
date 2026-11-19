// Package proxyproto encodes and parses PROXY protocol v2 headers
// (https://www.haproxy.org/download/2.8/doc/proxy-protocol.txt), so a backend
// behind edge-lb sees the real client address.
package proxyproto

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Signature is the fixed 12-byte v2 preamble.
var Signature = []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A}

const (
	cmdLocal = 0x20 // version 2, LOCAL (health checks: no client)
	cmdProxy = 0x21 // version 2, PROXY
	famTCP4  = 0x11
	famTCP6  = 0x21
	famUnspc = 0x00
)

// Header is a decoded v2 header. Local is true for a LOCAL command, in which
// case Source and Dest are invalid.
type Header struct {
	Local  bool
	Source netip.AddrPort
	Dest   netip.AddrPort
}

// Encode returns the v2 header for a proxied TCP connection from src to dst.
// If either address is invalid, or the families differ, it encodes LOCAL.
func Encode(src, dst netip.AddrPort) []byte {
	s, d := src.Addr().Unmap(), dst.Addr().Unmap()
	if !src.IsValid() || !dst.IsValid() || s.Is4() != d.Is4() {
		return EncodeLocal()
	}
	var b []byte
	b = append(b, Signature...)
	if s.Is4() {
		b = append(b, cmdProxy, famTCP4, 0, 12)
		s4, d4 := s.As4(), d.As4()
		b = append(b, s4[:]...)
		b = append(b, d4[:]...)
	} else {
		b = append(b, cmdProxy, famTCP6, 0, 36)
		s16, d16 := s.As16(), d.As16()
		b = append(b, s16[:]...)
		b = append(b, d16[:]...)
	}
	b = binary.BigEndian.AppendUint16(b, src.Port())
	b = binary.BigEndian.AppendUint16(b, dst.Port())
	return b
}

// EncodeLocal returns a LOCAL header, used for connections the proxy makes
// on its own behalf (health checks).
func EncodeLocal() []byte {
	b := append([]byte(nil), Signature...)
	return append(b, cmdLocal, famUnspc, 0, 0)
}

// ErrNoHeader means the connection did not start with a v2 signature.
var ErrNoHeader = errors.New("proxyproto: no v2 signature")

// maxLen bounds the header so a peer can't make us allocate 64 KiB.
const maxLen = 1024

// Read parses one v2 header from r.
func Read(r io.Reader) (Header, error) {
	var fixed [16]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return Header{}, fmt.Errorf("proxyproto: reading header: %w", err)
	}
	for i := range Signature {
		if fixed[i] != Signature[i] {
			return Header{}, ErrNoHeader
		}
	}
	verCmd, fam := fixed[12], fixed[13]
	n := int(binary.BigEndian.Uint16(fixed[14:16]))
	if verCmd>>4 != 2 {
		return Header{}, fmt.Errorf("proxyproto: version %d", verCmd>>4)
	}
	if n > maxLen {
		return Header{}, fmt.Errorf("proxyproto: header length %d too large", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return Header{}, fmt.Errorf("proxyproto: reading addresses: %w", err)
	}
	switch verCmd & 0x0F {
	case 0x0:
		return Header{Local: true}, nil
	case 0x1:
	default:
		return Header{}, fmt.Errorf("proxyproto: unknown command %#x", verCmd&0x0F)
	}
	switch fam {
	case famTCP4:
		if n < 12 {
			return Header{}, errors.New("proxyproto: short TCP4 address block")
		}
		s := netip.AddrFrom4([4]byte(body[0:4]))
		d := netip.AddrFrom4([4]byte(body[4:8]))
		return Header{
			Source: netip.AddrPortFrom(s, binary.BigEndian.Uint16(body[8:10])),
			Dest:   netip.AddrPortFrom(d, binary.BigEndian.Uint16(body[10:12])),
		}, nil
	case famTCP6:
		if n < 36 {
			return Header{}, errors.New("proxyproto: short TCP6 address block")
		}
		s := netip.AddrFrom16([16]byte(body[0:16]))
		d := netip.AddrFrom16([16]byte(body[16:32]))
		return Header{
			Source: netip.AddrPortFrom(s, binary.BigEndian.Uint16(body[32:34])),
			Dest:   netip.AddrPortFrom(d, binary.BigEndian.Uint16(body[34:36])),
		}, nil
	default:
		// Unsupported family (UDP, unix): treat like LOCAL, as the spec allows.
		return Header{Local: true}, nil
	}
}

// Listener wraps a net.Listener whose peers send a v2 header first. The
// header is read in a goroutine per connection (bounded by HeaderTimeout), so
// one slow peer can't block Accept, and RemoteAddr is correct from the start.
type Listener struct {
	net.Listener
	HeaderTimeout time.Duration
	// OnError is called for connections dropped because of a bad header.
	OnError func(error)

	once  sync.Once
	ch    chan net.Conn
	errCh chan error
}

// Conn is a connection whose header has been read.
type Conn struct {
	net.Conn
	r      *bufio.Reader
	Header Header
}

func (c *Conn) Read(p []byte) (int, error) { return c.r.Read(p) }

// RemoteAddr returns the client address from the header, or the socket peer
// for LOCAL connections.
func (c *Conn) RemoteAddr() net.Addr {
	if c.Header.Local {
		return c.Conn.RemoteAddr()
	}
	return net.TCPAddrFromAddrPort(c.Header.Source)
}

func (l *Listener) start() {
	l.ch = make(chan net.Conn)
	l.errCh = make(chan error, 1)
	go func() {
		for {
			raw, err := l.Listener.Accept()
			if err != nil {
				l.errCh <- err
				close(l.ch)
				return
			}
			go l.handshake(raw)
		}
	}()
}

func (l *Listener) handshake(raw net.Conn) {
	to := l.HeaderTimeout
	if to == 0 {
		to = 5 * time.Second
	}
	_ = raw.SetReadDeadline(time.Now().Add(to))
	br := bufio.NewReader(raw)
	h, err := Read(br)
	if err != nil {
		if l.OnError != nil {
			l.OnError(err)
		}
		raw.Close()
		return
	}
	_ = raw.SetReadDeadline(time.Time{})
	c := &Conn{Conn: raw, r: br, Header: h}
	defer func() {
		if recover() != nil { // channel closed: listener shut down
			raw.Close()
		}
	}()
	l.ch <- c
}

// Accept returns the next connection whose header parsed.
func (l *Listener) Accept() (net.Conn, error) {
	l.once.Do(l.start)
	c, ok := <-l.ch
	if !ok {
		err := <-l.errCh
		l.errCh <- err
		return nil, err
	}
	return c, nil
}
