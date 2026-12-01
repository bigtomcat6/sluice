package opendesign

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func trustedControlTestTransport(t *testing.T, server *httptest.Server) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previous
		transport.CloseIdleConnections()
	})
}

func TestClientTransportAvoidsBrokenIPv6Handshake(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "ready")
	}))
	t.Cleanup(server.Close)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	broken, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
	if err != nil {
		t.Skip("IPv6 loopback unavailable")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := broken.Accept()
			if err != nil {
				return
			}
			_ = conn.Close() // TCP succeeds, but the IPv6 TLS path is unusable.
		}
	}()
	t.Cleanup(func() { _ = broken.Close(); <-done })
	trustedControlTestTransport(t, server)
	// Reproduce the observed address-selection result deterministically instead
	// of depending on the machine's localhost DNS ordering.
	http.DefaultTransport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp6", broken.Addr().String())
	}
	client := NewClient()
	response, err := client.httpClient().Get("https://localhost:" + strconv.Itoa(port))
	if err != nil {
		t.Fatalf("healthy IPv4 endpoint was unavailable: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "ready" || requests.Load() != 1 {
		t.Fatalf("request did not complete exactly once: body=%q requests=%d err=%v", body, requests.Load(), err)
	}
}

func TestClientTransportIPv6Only(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("IPv6 loopback unavailable")
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ipv6-ready")
	}))
	_ = server.Listener.Close()
	server.Listener = listener
	server.StartTLS()
	t.Cleanup(server.Close)
	trustedControlTestTransport(t, server)
	response, err := NewClient().httpClient().Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "ipv6-ready" {
		t.Fatalf("IPv6-only response=%q err=%v", body, err)
	}
}

func TestClientTransportStillVerifiesCertificates(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	t.Cleanup(server.Close)
	response, err := NewClient().httpClient().Get(server.URL)
	if response != nil {
		response.Body.Close()
	}
	if err == nil || requests.Load() != 0 {
		t.Fatal("untrusted certificate was accepted")
	}
}

func TestControlDialSlowIPv4KeepsIPv6Budget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	dial := controlDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
		if network == "tcp4" {
			<-ctx.Done() // A silently blackholed IPv4 route, not an immediate refusal.
			return nil, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return left, nil
	})
	conn, err := dial(ctx, "tcp", "synthetic.example:443")
	if err != nil || conn != left || ctx.Err() != nil {
		t.Fatalf("usable IPv6 lost its connection budget: err=%v context=%v", err, ctx.Err())
	}
}

func TestControlDialSlowIPv4SurvivesUnavailableIPv6(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	dial := controlDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
		if network == "tcp6" {
			return nil, net.ErrClosed
		}
		select {
		case <-time.After(300 * time.Millisecond):
			return left, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	conn, err := dial(ctx, "tcp", "synthetic.example:443")
	if err != nil || conn != left {
		t.Fatalf("healthy slow IPv4 was discarded: %v", err)
	}
}

func TestControlDialClosesLateConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	late, peer := net.Pipe()
	winner, other := net.Pipe()
	defer late.Close()
	defer peer.Close()
	defer winner.Close()
	defer other.Close()
	release := make(chan struct{})
	dial := controlDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
		if network == "tcp4" {
			select {
			case <-release:
			case <-time.After(600 * time.Millisecond):
			}
			return late, nil // Simulate a dialer that completes after cancellation.
		}
		return winner, nil
	})
	conn, err := dial(ctx, "tcp", "synthetic.example:443")
	close(release)
	if err != nil || conn != winner {
		t.Fatalf("IPv6 did not win the stalled connection: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err := peer.Read(b[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("late losing connection was not closed: %v", err)
	}
}

func TestResolvedControlDialDoesNotWaitForFirstAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	dial := resolvedControlDialContext(
		func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}, {IP: net.ParseIP("192.0.2.2")}}, nil
		},
		func(ctx context.Context, network, address string) (net.Conn, error) {
			if address == "192.0.2.1:443" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return left, nil
		},
	)
	conn, err := dial(ctx, "tcp", "synthetic.example:443")
	if err != nil || conn != left || ctx.Err() != nil {
		t.Fatalf("working second address was starved: %v", err)
	}
}

func TestControlAddressDialClosesLateConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	late, peer := net.Pipe()
	winner, other := net.Pipe()
	defer late.Close()
	defer peer.Close()
	defer winner.Close()
	defer other.Close()
	release := make(chan struct{})
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "slow:443" {
			<-release
			return late, nil
		}
		return winner, nil
	}
	conn, err := dialControlAddresses(ctx, "tcp4", []string{"slow:443", "healthy:443"}, dial)
	close(release)
	if err != nil || conn != winner {
		t.Fatalf("healthy address did not win: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err := peer.Read(b[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("late address connection leaked: %v", err)
	}
}
