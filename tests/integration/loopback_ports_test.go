package integration

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// shardPortsEnv is set by `go run ./scripts/verify integration`, which runs
// this package as several concurrent test processes. Each process gets its
// own "lo-hi" window below the kernel's ephemeral range, so a port one shard
// probes and releases cannot be handed to another shard's Core (or to an
// outbound connection) before this shard's Core binds it. The literal is
// shared with scripts/verify, whose tests check that it stays in sync.
const shardPortsEnv = "ROUTER_TEST_SHARD_PORTS"

var shardPorts struct {
	sync.Mutex
	once      sync.Once
	lo, hi    int
	next      int
	windowErr error
}

func shardPortWindow() (lo, hi int, ok bool, err error) {
	shardPorts.once.Do(func() {
		raw := os.Getenv(shardPortsEnv)
		if raw == "" {
			return
		}
		loText, hiText, found := strings.Cut(raw, "-")
		lo, errLo := strconv.Atoi(loText)
		hi, errHi := strconv.Atoi(hiText)
		if !found || errLo != nil || errHi != nil || lo < 1024 || hi > 65535 || lo > hi {
			shardPorts.windowErr = fmt.Errorf("%s=%q: want lo-hi within 1024-65535", shardPortsEnv, raw)
			return
		}
		shardPorts.lo, shardPorts.hi, shardPorts.next = lo, hi, lo
	})
	if shardPorts.windowErr != nil {
		return 0, 0, false, shardPorts.windowErr
	}
	return shardPorts.lo, shardPorts.hi, shardPorts.lo != 0, nil
}

// reserveLoopbackAddrs returns count distinct loopback addresses that were
// free when probed. Every probe stays bound until all are chosen, so two of
// them can never share a port. Without a shard window it asks the kernel for
// ephemeral ports; with one it walks this process's window in order, so a
// released port is not reused until the window wraps.
func reserveLoopbackAddrs(t testing.TB, count int) []string {
	t.Helper()
	lo, hi, windowed, err := shardPortWindow()
	if err != nil {
		t.Fatal(err)
	}
	listeners := make([]net.Listener, 0, count)
	closeAll := func() {
		for _, held := range listeners {
			_ = held.Close()
		}
	}
	if windowed {
		shardPorts.Lock()
		defer shardPorts.Unlock()
	}
	for tried := 0; len(listeners) < count; tried++ {
		addr := "127.0.0.1:0"
		if windowed {
			if tried > hi-lo {
				closeAll()
				t.Fatalf("no free loopback port left in %s window %d-%d", shardPortsEnv, lo, hi)
			}
			addr = "127.0.0.1:" + strconv.Itoa(shardPorts.next)
			if shardPorts.next++; shardPorts.next > hi {
				shardPorts.next = lo
			}
		}
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			if windowed {
				continue // taken by something outside this process; try the next one
			}
			closeAll()
			t.Fatal(err)
		}
		listeners = append(listeners, ln)
	}
	addrs := make([]string, 0, count)
	for _, ln := range listeners {
		addrs = append(addrs, ln.Addr().String())
	}
	closeAll()
	return addrs
}
