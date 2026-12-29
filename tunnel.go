package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
)

type tunnelSpec struct {
	target      string
	bind        netip.AddrPort
	destination string // empty only for local authenticated SOCKS5
	auth        socksCredentials
}

// Hash the configured values once, outside the per-connection path. Both
// comparisons then operate on fixed-size inputs even for different lengths.
type socksCredentials struct {
	user, password [sha256.Size]byte
}

func socksDigests(user, password []byte) socksCredentials {
	return socksCredentials{sha256.Sum256(user), sha256.Sum256(password)}
}

func parseTunnel(args []string) (tunnelSpec, error) {
	var spec tunnelSpec
	fs := quietFlagSet("tunnel")
	fs.StringVar(&spec.target, "target", "", "paired device")
	user := fs.String("socks-user", "wanctl", "local SOCKS5 user")
	var mode, value string
	for _, option := range []string{"L", "D"} {
		fs.Func(option, "local TCP forward", func(s string) error {
			if mode != "" {
				return errors.New("choose exactly one of -L or -D")
			}
			mode, value = option, s
			return nil
		})
	}
	if err := fs.Parse(args); err != nil {
		return spec, err
	}
	if mode == "" || fs.NArg() != 0 || strings.TrimSpace(spec.target) == "" {
		return spec, errors.New("usage: wanctl tunnel --target DEVICE (-L PORT:HOST:PORT | -D PORT)")
	}
	if os.Getenv("WANCTL_WORKSPACE") != "" {
		return spec, errors.New("tunnel is unavailable in a workspace")
	}
	port := strings.TrimPrefix(value, "127.0.0.1:")
	if mode == "L" {
		var ok bool
		port, spec.destination, ok = strings.Cut(port, ":")
		if !ok {
			return spec, protocol.ErrTunnelTarget
		}
		if _, _, err := protocol.ParseTunnelTarget(spec.destination); err != nil {
			return spec, err
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return spec, errors.New("local listener must be [127.0.0.1:]PORT with port 1-65535")
	}
	spec.bind = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(n))
	if mode == "D" {
		password := os.Getenv("WANCTL_SOCKS_PASSWORD")
		if len(*user) == 0 || len(*user) > 255 || len(password) == 0 || len(password) > 255 {
			return tunnelSpec{}, errors.New("-D requires WANCTL_SOCKS_PASSWORD and a SOCKS user of 1-255 bytes each")
		}
		spec.auth = socksDigests([]byte(*user), []byte(password))
	}
	return spec, nil
}

func cmdTunnel(parent context.Context, args []string) error {
	spec, err := parseTunnel(args)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c, err := client.New()
	if err != nil {
		return err
	}
	conn, err := c.DialExtension(ctx, spec.target)
	if err != nil {
		return err
	}
	mux, err := pluginhost.NewMux(ctx, conn, true)
	if err != nil {
		return err
	}
	defer mux.Close()
	listener, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(spec.bind))
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "tunnel listening on %s\n", listener.Addr())
	return spec.serve(ctx, listener, mux)
}

func (spec tunnelSpec) serve(parent context.Context, listener *net.TCPListener, mux *pluginhost.Mux) error {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	wg.Go(func() {
		select {
		case <-mux.Done():
			cancel()
		case <-ctx.Done():
		}
		_ = listener.Close()
	})
	slots := make(chan struct{}, pluginhost.MaxTunnelStreams)
	for {
		socket, err := listener.AcceptTCP()
		if err != nil {
			if parent.Err() != nil {
				return nil
			}
			if ctx.Err() != nil {
				return errors.New("tunnel disconnected")
			}
			return err
		}
		select {
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()
				defer socket.Close()
				stop := context.AfterFunc(ctx, func() { socket.Close() })
				defer stop()
				if err := spec.forward(ctx, socket, mux); errors.Is(err, pluginhost.ErrDenied) {
					fmt.Fprintln(os.Stderr, "network.connect denied by device policy")
				}
			})
		default:
			_ = socket.Close()
		}
	}
}

func (spec tunnelSpec) forward(ctx context.Context, socket *net.TCPConn, mux *pluginhost.Mux) error {
	destination := spec.destination
	dynamic := destination == ""
	if dynamic {
		if err := socket.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return err
		}
		var err error
		destination, err = socksConnect(socket, spec.auth)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.AfterFunc(12*time.Second, cancel)
	// Both modes request one exact local TCP forward per connection. The
	// SOCKS negotiation and credentials never enter the extension stream.
	stream, err := mux.Open(ctx, pluginhost.OpenRequest{
		RequestID: rand.Text(), Plugin: "tunnel", Method: "connect", Resource: destination,
		Deadline: time.Now().Add(time.Minute),
		Forward:  pluginhost.Forward{Mode: "-L", Network: "tcp", Bind: spec.bind},
	})
	timer.Stop()
	if err != nil {
		if dynamic {
			code := byte(5)
			if errors.Is(err, pluginhost.ErrDenied) {
				code = 2
			}
			_ = socksReply(socket, code)
		}
		return err
	}
	defer stream.Close()
	if dynamic {
		if err := socksReply(socket, 0); err != nil {
			return err
		}
		if err := socket.SetDeadline(time.Time{}); err != nil {
			return err
		}
	}
	return pluginhost.ForwardTCP(ctx, socket, stream)
}

// RFC 1928/1929. Read exactly the negotiation bytes so an immediately
// pipelined application request stays on the socket for the TCP pump.
func socksConnect(c io.ReadWriter, want socksCredentials) (string, error) {
	var head [4]byte
	read := func(b []byte) bool {
		_, err := io.ReadFull(c, b)
		return err == nil
	}
	field := func() []byte {
		var size [1]byte
		if !read(size[:]) || size[0] == 0 {
			return nil
		}
		b := make([]byte, size[0])
		if !read(b) {
			return nil
		}
		return b
	}
	if !read(head[:1]) || head[0] != 5 || !bytes.Contains(field(), []byte{2}) {
		_, _ = c.Write([]byte{5, 0xff})
		return "", errSOCKS
	}
	if _, err := c.Write([]byte{5, 2}); err != nil {
		return "", err
	}
	if !read(head[:1]) || head[0] != 1 {
		_, _ = c.Write([]byte{1, 1})
		return "", errSOCKS
	}
	got := socksDigests(field(), field())
	if subtle.ConstantTimeCompare(got.user[:], want.user[:])&subtle.ConstantTimeCompare(got.password[:], want.password[:]) != 1 {
		_, _ = c.Write([]byte{1, 1})
		return "", errSOCKS
	}
	if _, err := c.Write([]byte{1, 0}); err != nil {
		return "", err
	}
	if !read(head[:]) || head[0] != 5 || head[2] != 0 {
		return "", socksReply(c, 1)
	}
	if head[1] != 1 {
		return "", socksReply(c, 7) // never BIND or UDP ASSOCIATE
	}
	var host string
	switch head[3] {
	case 1:
		var ip [4]byte
		if !read(ip[:]) {
			return "", errSOCKS
		}
		host = netip.AddrFrom4(ip).String()
	case 3:
		host = string(field())
	case 4:
		var ip [16]byte
		if !read(ip[:]) {
			return "", errSOCKS
		}
		host = netip.AddrFrom16(ip).String()
	default:
		return "", socksReply(c, 8)
	}
	if host == "" || !read(head[:2]) {
		return "", errSOCKS
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(head[:2]))))
	if _, _, err := protocol.ParseTunnelTarget(target); err != nil {
		return "", socksReply(c, 2)
	}
	return target, nil
}

var errSOCKS = errors.New("SOCKS5 negotiation rejected")

func socksReply(w io.Writer, code byte) error {
	_, err := w.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	if code != 0 {
		return errSOCKS
	}
	return err
}
