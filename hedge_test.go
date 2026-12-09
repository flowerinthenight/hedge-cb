package hedge

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	spindle "github.com/flowerinthenight/spindle-cb"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type testClock struct{}

func (testClock) Now() (spindle.ClockReading, error) {
	now := time.Now().UTC()
	return spindle.ClockReading{
		Earliest: now.Add(-time.Millisecond),
		Latest:   now.Add(time.Millisecond),
		Status:   spindle.ClockStatusSynchronized,
	}, nil
}

func (testClock) Close() {}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestPostgresCluster(t *testing.T) {
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_DSN not set, skipping PostgreSQL integration test")
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	tableName := fmt.Sprintf("hedge_test_%d", time.Now().UnixNano()%1000000000)
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s", tableName))
	})

	p1 := freeTCPPort(t)
	g1 := freeTCPPort(t)
	addr1 := fmt.Sprintf("127.0.0.1:%d", p1)
	gaddr1 := fmt.Sprintf("127.0.0.1:%d", g1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	op := New(db, addr1, tableName, "hedge-pg-test",
		WithDuration(5),
		WithGroupSyncInterval(2*time.Second),
		WithGrpcHostPort(gaddr1),
		WithEnsureTable(true),
		WithClock(testClock{}),
		WithLogger(log.New(io.Discard, "", 0)),
		WithLeaderHandler(nil, func(data any, msg []byte) ([]byte, error) {
			return []byte("pong:" + string(msg)), nil
		}),
		WithBroadcastHandler(nil, func(data any, msg []byte) ([]byte, error) {
			return []byte("bc:" + string(msg)), nil
		}),
	)

	done := make(chan error, 1)
	go op.Run(ctx, done)

	var isLeader bool
	for i := 0; i < 30; i++ {
		isLeader, _ = op.HasLock()
		if isLeader && op.IsRunning() {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !isLeader {
		t.Fatal("expected single node to become leader")
	}

	leader, err := op.Leader()
	if err != nil {
		t.Fatalf("Leader() err: %v", err)
	}
	if leader != addr1 {
		t.Fatalf("Leader() = %q; want %q", leader, addr1)
	}

	reply, err := op.Send(ctx, []byte("hello"))
	if err != nil {
		t.Fatalf("Send() err: %v", err)
	}
	if string(reply) != "pong:hello" {
		t.Fatalf("Send() reply = %q; want %q", string(reply), "pong:hello")
	}

	outs := op.Broadcast(ctx, []byte("all"))
	if len(outs) == 0 {
		t.Fatal("expected at least 1 Broadcast reply")
	}
	found := false
	for _, o := range outs {
		if o.Error == nil && strings.Contains(string(o.Reply), "bc:all") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected bc:all in broadcast outputs, got %+v", outs)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() exit err: %v", err)
	}
}

func TestPureMethods(t *testing.T) {
	op := New(nil, "localhost:12345", "lock", "name")
	if op.HostPort() != "localhost:12345" {
		t.Errorf("expected localhost:12345, got %s", op.HostPort())
	}
	if op.Name() != "localhost:12345" {
		t.Errorf("expected localhost:12345, got %s", op.Name())
	}
	if op.IsRunning() {
		t.Errorf("expected IsRunning() to be false")
	}
	if hl, tok := op.HasLock(); hl || tok != 0 {
		t.Errorf("expected HasLock()=(false, 0), got (%v, %d)", hl, tok)
	}
}

func TestOptions(t *testing.T) {
	logger := log.New(io.Discard, "", log.LstdFlags)
	inCh := make(chan *StreamMessage)
	outCh := make(chan *StreamMessage)

	var leaderCbCalled bool
	leaderCb := func(ctx context.Context, state LeaderState) { leaderCbCalled = true }

	var handlerCbCalled bool
	handlerCb := func(data any, msg []byte) ([]byte, error) {
		handlerCbCalled = true
		return nil, nil
	}

	op := New(nil, "localhost:12345", "lock", "name",
		WithDuration(10),
		WithGroupSyncInterval(5*time.Second),
		WithLogger(logger),
		WithGrpcHostPort("localhost:9090"),
		WithBroadcastPoolSize(4),
		WithBroadcastTimeout(3*time.Second),
		WithEnsureTable(true),
		WithClock(testClock{}),
		WithLeaderCallback("lcb", leaderCb),
		WithLeaderHandler("lhcb", handlerCb),
		WithBroadcastHandler("bhcb", handlerCb),
		WithMembersChangedHandler("mhcb", handlerCb),
		WithLeaderStreamChannels(inCh, outCh),
		WithBroadcastStreamChannels(inCh, outCh),
	)

	if op.lockTimeout != 10 {
		t.Errorf("expected lockTimeout=10, got %d", op.lockTimeout)
	}
	if op.syncInterval != 5*time.Second {
		t.Errorf("expected syncInterval=5s, got %v", op.syncInterval)
	}
	if op.logger != logger {
		t.Errorf("logger not set correctly")
	}
	if op.grpcHostPort != "localhost:9090" {
		t.Errorf("expected grpcHostPort=localhost:9090, got %s", op.grpcHostPort)
	}
	if op.broadcastPoolSize != 4 {
		t.Errorf("expected broadcastPoolSize=4, got %d", op.broadcastPoolSize)
	}
	if op.broadcastTimeout != 3*time.Second {
		t.Errorf("expected broadcastTimeout=3s, got %v", op.broadcastTimeout)
	}
	if !op.ensureTable {
		t.Errorf("expected ensureTable=true")
	}
	if op.clock == nil {
		t.Errorf("expected clock to be set")
	}

	if op.cbLeaderData != "lcb" || op.cbLeader == nil {
		t.Errorf("leader callback not set correctly")
	} else {
		op.cbLeader(context.Background(), LeaderState{})
		if !leaderCbCalled {
			t.Errorf("expected leader callback to be called")
		}
	}

	if op.fnLdrData != "lhcb" || op.fnLeader == nil {
		t.Errorf("leader handler not set correctly")
	} else {
		op.fnLeader(nil, nil)
		if !handlerCbCalled {
			t.Errorf("expected handler callback to be called")
		}
	}

	handlerCbCalled = false
	if op.fnBcData != "bhcb" || op.fnBroadcast == nil {
		t.Errorf("broadcast handler not set correctly")
	} else {
		op.fnBroadcast(nil, nil)
		if !handlerCbCalled {
			t.Errorf("expected broadcast handler to be called")
		}
	}

	handlerCbCalled = false
	if op.fnMemChangedData != "mhcb" || op.fnMemberChanged == nil {
		t.Errorf("members changed handler not set correctly")
	} else {
		op.fnMemberChanged(nil, nil)
		if !handlerCbCalled {
			t.Errorf("expected members changed handler to be called")
		}
	}

	if op.leaderStreamIn != inCh || op.leaderStreamOut != outCh {
		t.Errorf("leader stream channels not set correctly")
	}
	if op.broadcastStreamIn != inCh || op.broadcastStreamOut != outCh {
		t.Errorf("broadcast stream channels not set correctly")
	}
}

func TestMembersManagement(t *testing.T) {
	op := New(nil, "localhost:12345", "lock", "name")
	op.addMember("node1")
	op.addMember("node2")

	members := op.getMembers()
	if len(members) != 2 {
		t.Errorf("expected 2 members, got %d", len(members))
	}
	if _, ok := members["node1"]; !ok {
		t.Errorf("node1 not found in members")
	}

	op.delMember("node1")
	members = op.getMembers()
	if len(members) != 1 {
		t.Errorf("expected 1 member, got %d", len(members))
	}

	newMembers := map[string]struct{}{"node3": {}, "node4": {}}
	op.setMembers(newMembers)
	members = op.getMembers()
	if len(members) != 2 {
		t.Errorf("expected 2 members, got %d", len(members))
	}

	encoded := op.encodeMembers()
	dec, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("failed to decode members: %v", err)
	}

	var decodedMembers map[string]struct{}
	if err := json.Unmarshal(dec, &decodedMembers); err != nil {
		t.Fatalf("failed to unmarshal members: %v", err)
	}
	if len(decodedMembers) != 2 {
		t.Errorf("expected 2 decoded members, got %d", len(decodedMembers))
	}

	sliceMembers := op.Members()
	if len(sliceMembers) != 2 {
		t.Errorf("Members() mismatch, got %v", sliceMembers)
	}
}

func TestBuildAckReply(t *testing.T) {
	op := New(nil, "localhost:12345", "lock", "name")
	reply := op.buildAckReply(nil)
	if reply != CmdAck+"\n" {
		t.Errorf("expected ACK\\n, got %q", reply)
	}

	err := ErrNotRunning
	reply = op.buildAckReply(err)
	encodedErr := base64.StdEncoding.EncodeToString([]byte(err.Error()))
	expected := CmdAck + " " + encodedErr + "\n"
	if reply != expected {
		t.Errorf("expected %q, got %q", expected, reply)
	}
}
