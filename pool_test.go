package hedge

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubPeer struct {
	ln      net.Listener
	quit    chan struct{}
	accepts atomic.Int32
	reply   func(req string) string
}

func newStubPeer(t *testing.T, reply func(string) string) *stubPeer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	sp := &stubPeer{ln: ln, quit: make(chan struct{}), reply: reply}
	go sp.serve()
	t.Cleanup(sp.close)
	return sp
}

func (sp *stubPeer) addr() string { return sp.ln.Addr().String() }

func (sp *stubPeer) close() {
	select {
	case <-sp.quit:
	default:
		close(sp.quit)
	}
	sp.ln.Close()
}

func (sp *stubPeer) serve() {
	for {
		conn, err := sp.ln.Accept()
		if err != nil {
			return
		}
		sp.accepts.Add(1)
		go sp.handle(conn)
	}
}

func (sp *stubPeer) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if sp.reply == nil {
			<-sp.quit
			return
		}
		c.Write([]byte(sp.reply(strings.TrimSuffix(line, "\n")) + "\n"))
	}
}

func newTestOp(poolSize int, timeout time.Duration) *Op {
	op := &Op{broadcastTimeout: timeout}
	op.pool = newConnPool(poolSize)
	return op
}

func TestBroadcastPool_StalledPeerTimesOut(t *testing.T) {
	sp := newStubPeer(t, nil)
	op := newTestOp(2, 300*time.Millisecond)

	start := time.Now()
	_, err := op.broadcastTo(context.Background(), sp.addr(), "PING\n", op.broadcastTimeout)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("took %v; deadline should bound it near %v", elapsed, op.broadcastTimeout)
	}
	if n := op.pool.idleLen(sp.addr()); n != 0 {
		t.Fatalf("expected the failed conn to be discarded, idle=%d", n)
	}
}

func TestBroadcastPool_ContextDeadlineWins(t *testing.T) {
	sp := newStubPeer(t, nil)
	op := newTestOp(2, 10*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := op.broadcastTo(ctx, sp.addr(), "PING\n", op.broadcastTimeout)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error from ctx deadline")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("took %v; ctx deadline (250ms) should win over timeout (10s)", elapsed)
	}
}

func TestBroadcastPool_ReusesConnection(t *testing.T) {
	sp := newStubPeer(t, func(req string) string { return req })
	op := newTestOp(2, 2*time.Second)

	for i := 0; i < 5; i++ {
		reply, err := op.broadcastTo(context.Background(), sp.addr(), fmt.Sprintf("REQ-%d\n", i), op.broadcastTimeout)
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if want := fmt.Sprintf("REQ-%d", i); reply != want {
			t.Fatalf("call %d: reply=%q want %q", i, reply, want)
		}
	}

	if n := sp.accepts.Load(); n != 1 {
		t.Fatalf("expected exactly 1 connection for 5 sequential calls, got %d", n)
	}
	if n := op.pool.idleLen(sp.addr()); n != 1 {
		t.Fatalf("expected 1 idle pooled conn, got %d", n)
	}
}

func TestBroadcastPool_RemoveClosesConns(t *testing.T) {
	sp := newStubPeer(t, func(req string) string { return req })
	op := newTestOp(2, 2*time.Second)

	if _, err := op.broadcastTo(context.Background(), sp.addr(), "HI\n", op.broadcastTimeout); err != nil {
		t.Fatal(err)
	}
	if op.pool.idleLen(sp.addr()) != 1 {
		t.Fatal("expected a pooled conn before remove")
	}
	op.pool.remove(sp.addr())
	if n := op.pool.idleLen(sp.addr()); n != 0 {
		t.Fatalf("expected 0 idle conns after remove, got %d", n)
	}
}

func TestBroadcastPool_ConcurrentNoCrossedReplies(t *testing.T) {
	sp := newStubPeer(t, func(req string) string { return req })
	op := newTestOp(2, 3*time.Second)

	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := fmt.Sprintf("TOKEN-%d", i)
			reply, err := op.broadcastTo(context.Background(), sp.addr(), req+"\n", op.broadcastTimeout)
			if err != nil {
				errs <- err
				return
			}
			if reply != req {
				errs <- fmt.Errorf("crossed reply: sent %q got %q", req, reply)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	if idle := op.pool.idleLen(sp.addr()); idle > 2 {
		t.Fatalf("pool exceeded size: idle=%d > 2", idle)
	}
}

func TestBroadcastPool_DisabledDialsPerCall(t *testing.T) {
	sp := newStubPeer(t, func(req string) string { return req })
	op := newTestOp(0, 2*time.Second)

	const calls = 4
	for i := 0; i < calls; i++ {
		if _, err := op.broadcastTo(context.Background(), sp.addr(), "X\n", op.broadcastTimeout); err != nil {
			t.Fatal(err)
		}
	}

	if n := sp.accepts.Load(); n != calls {
		t.Fatalf("pooling disabled: expected %d dials, got %d", calls, n)
	}
	if n := op.pool.idleLen(sp.addr()); n != 0 {
		t.Fatalf("pooling disabled: expected 0 idle conns, got %d", n)
	}
}
