package hedge

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/flowerinthenight/hedge-proto"
	spindle "github.com/flowerinthenight/spindle-cb"
	"github.com/google/uuid"
	gaxv2 "github.com/googleapis/gax-go/v2"
	"github.com/hashicorp/memberlist"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"
)

const (
	CmdLeader    = "LDR" // for leader confirmation, reply="ACK"
	CmdSend      = "SND" // member to leader, fmt="SND <base64(payload)>"
	CmdPing      = "HEY" // heartbeat to indicate availability, fmt="HEY [id]"
	CmdMembers   = "MEM" // members info from leader to all, fmt="MEM base64(JSON(members))"
	CmdBroadcast = "ALL" // broadcast to all, fmt="ALL base64(payload)"
	CmdAck       = "ACK" // generic reply, fmt="ACK"|"ACK base64(err)"|"ACK base64(JSON(members))"
)

var (
	ErrNotRunning   = errors.New("hedge: not running")
	ErrNoLeader     = errors.New("hedge: no leader available")
	ErrNoHandler    = errors.New("hedge: no message handler")
	ErrNotSupported = errors.New("hedge: not supported")
	ErrInvalidConn  = errors.New("hedge: invalid connection")

	cctx = func(ctx context.Context) context.Context {
		return context.WithValue(ctx, struct{}{}, nil)
	}
)

type FnMsgHandler func(data any, msg []byte) ([]byte, error)

type Option interface {
	Apply(*Op)
}

type withDuration int64

func (w withDuration) Apply(op *Op) { op.lockTimeout = int64(w) }

// WithDuration sets Op's internal spindle object's lease duration in seconds.
// Defaults to 30s when not set. Minimum value is 5s.
func WithDuration(v int64) Option { return withDuration(v) }

type withGroupSyncInterval time.Duration

func (w withGroupSyncInterval) Apply(op *Op) { op.syncInterval = time.Duration(w) }

// WithGroupSyncInterval sets the internal interval timeout to sync membership
// within the group. If not set, defaults to 30s. Minimum value is 2s.
func WithGroupSyncInterval(v time.Duration) Option { return withGroupSyncInterval(v) }

// LeaderState represents the state of the lock passed to the leader callback.
type LeaderState struct {
	Data   any   // arbitrary data
	Leader bool  // true if leader
	Token  int64 // monotonic fencing token
}

// FnLeaderCallback is the node's callback function when a leader node is selected (or deselected).
type FnLeaderCallback func(ctx context.Context, state LeaderState)

type withLeaderCallback struct {
	d any
	f FnLeaderCallback
}

func (w withLeaderCallback) Apply(op *Op) {
	op.cbLeaderData = w.d
	op.cbLeader = w.f
}

// WithLeaderCallback sets the node's callback function that will be called
// when a leader node is selected (or deselected).
func WithLeaderCallback(d any, f FnLeaderCallback) Option {
	return withLeaderCallback{d, f}
}

type withLeaderHandler struct {
	d any
	h FnMsgHandler
}

func (w withLeaderHandler) Apply(op *Op) {
	op.fnLdrData = w.d
	op.fnLeader = w.h
}

// WithLeaderHandler sets the node's callback function when it is the current
// leader and when members send messages to it using the Send(...) API. Any
// arbitrary data represented by d will be passed to the callback h every
// time it is called. If d is nil, the default callback data will be the *Op
// object itself. The handler's returning []byte will serve as reply.
func WithLeaderHandler(d any, h FnMsgHandler) Option {
	return withLeaderHandler{d, h}
}

type withBroadcastHandler struct {
	d any
	h FnMsgHandler
}

func (w withBroadcastHandler) Apply(op *Op) {
	op.fnBcData = w.d
	op.fnBroadcast = w.h
}

// WithBroadcastHandler sets the node's callback function for broadcast messages
// from anyone in the group using the Broadcast(...) API. Any arbitrary data
// represented by d will be passed to the callback h every time it is called.
// If d is nil, the default callback data will be the *Op object itself. The
// handler's returning []byte will serve as reply.
//
// A nil broadcast handler disables the internal heartbeat function.
func WithBroadcastHandler(d any, h FnMsgHandler) Option {
	return withBroadcastHandler{d, h}
}

type withMembersChangedHandler struct {
	d any
	h FnMsgHandler
}

func (w withMembersChangedHandler) Apply(op *Op) {
	op.fnMemChangedData = w.d
	op.fnMemberChanged = w.h
}

// WithMembersChangedHandler sets the leader node's callback function for member changes.
func WithMembersChangedHandler(d any, h FnMsgHandler) Option {
	return withMembersChangedHandler{d, h}
}

type withBroadcastPoolSize int

func (w withBroadcastPoolSize) Apply(op *Op) { op.broadcastPoolSize = int(w) }

// WithBroadcastPoolSize sets the per-peer connection pool size used by the unary
// Broadcast(...) API. Connections are reused across calls instead of dialed and
// closed each time, which removes TCP connection churn under load. Defaults to 2.
// A value of 0 disables pooling, restoring dial-per-call behavior.
func WithBroadcastPoolSize(n int) Option { return withBroadcastPoolSize(n) }

type withBroadcastTimeout time.Duration

func (w withBroadcastTimeout) Apply(op *Op) { op.broadcastTimeout = time.Duration(w) }

// WithBroadcastTimeout sets the default per-node round-trip timeout (dial + send +
// recv) for the unary Broadcast(...) API. Defaults to 5s. A per-call
// BroadcastArgs{Timeout: ...} overrides this.
func WithBroadcastTimeout(d time.Duration) Option { return withBroadcastTimeout(d) }

type withEnsureTable bool

func (w withEnsureTable) Apply(op *Op) { op.ensureTable = bool(w) }

// WithEnsureTable configures the internal spindle-cb lock to run
// CREATE TABLE IF NOT EXISTS for the lock table on startup.
func WithEnsureTable(v bool) Option { return withEnsureTable(v) }

type withClock struct{ c spindle.Clock }

func (w withClock) Apply(op *Op) { op.clock = w.c }

// WithClock overrides the default ClockBound client used by the internal
// spindle-cb lock. Intended for unit and integration tests.
func WithClock(c spindle.Clock) Option { return withClock{c} }

type withGrpcHostPort string

func (w withGrpcHostPort) Apply(op *Op) { op.grpcHostPort = string(w) }

// WithGrpcHostPort sets Op's internal grpc host/port address.
// Defaults to the internal TCP host:port+1.
func WithGrpcHostPort(v string) Option { return withGrpcHostPort(v) }

type StreamMessage struct {
	Payload *pb.Payload `json:"payload"`
	Error   error       `json:"error"`
}

type withLeaderStreamChannels struct {
	in  chan *StreamMessage
	out chan *StreamMessage
}

func (w withLeaderStreamChannels) Apply(op *Op) {
	op.leaderStreamIn = w.in
	op.leaderStreamOut = w.out
}

// WithLeaderStreamChannels sets the streaming input and output channels for sending
// streaming messages to the leader. All incoming stream messages to the leader will
// be sent to the `in` channel. A nil message indicates the end of the streaming data.
// After sending all messages to `in`, the handler will then listen to the `out` channel
// for reply messages. A nil message indicates the end of the reply stream.
func WithLeaderStreamChannels(in chan *StreamMessage, out chan *StreamMessage) Option {
	return withLeaderStreamChannels{in, out}
}

type withBroadcastStreamChannels struct {
	in  chan *StreamMessage
	out chan *StreamMessage
}

func (w withBroadcastStreamChannels) Apply(op *Op) {
	op.broadcastStreamIn = w.in
	op.broadcastStreamOut = w.out
}

// WithBroadcastStreamChannels sets the streaming input and output channels for broadcasting
// messages to all nodes. All incoming stream messages will be sent to the `in` channel. A
// nil message indicates the end of the streaming data. After sending all messages to `in`,
// the handler will then listen to the `out` channel for reply messages. A nil message
// indicates the end of the reply stream.
func WithBroadcastStreamChannels(in chan *StreamMessage, out chan *StreamMessage) Option {
	return withBroadcastStreamChannels{in, out}
}

type withLogger struct{ l *log.Logger }

func (w withLogger) Apply(op *Op) { op.logger = w.l }

// WithLogger sets Op's logger object. Can be silenced by setting v to:
//
//	log.New(io.Discard, "", 0)
func WithLogger(v *log.Logger) Option { return withLogger{v} }

// Op is our main instance for hedge operations.
type Op struct {
	hostPort     string        // this instance's id; address:port
	grpcHostPort string        // default is host:port+1 (from `hostPort`)
	db           *sql.DB       // PostgreSQL connection for spindle-cb
	lockTable    string        // spindle lock table
	lockName     string        // spindle lock name
	lockTimeout  int64         // spindle's lock lease duration in seconds
	ensureTable  bool          // passed to spindle.WithEnsureTable
	clock        spindle.Clock // optional ClockBound override for tests

	currentLeaderState atomic.Value // stores LeaderState

	cbLeader           FnLeaderCallback
	cbLeaderData       any
	fnLeader           FnMsgHandler // leader message handler
	fnLdrData          any          // arbitrary data passed to fnLeader
	fnBroadcast        FnMsgHandler // broadcast message handler
	fnBcData           any          // arbitrary data passed to fnBroadcast
	fnMemberChanged    FnMsgHandler // member changes message handler
	fnMemChangedData   any          // arbitrary data passed to fnMemberChanged
	leaderStreamIn     chan *StreamMessage
	leaderStreamOut    chan *StreamMessage
	broadcastStreamIn  chan *StreamMessage
	broadcastStreamOut chan *StreamMessage

	broadcastPoolSize int           // per-peer conn pool size for Broadcast; 0 disables pooling
	broadcastTimeout  time.Duration // default per-node round-trip timeout for Broadcast
	pool              *connPool     // client-side per-peer connection pool for Broadcast

	*spindle.Lock                     // handles our distributed lock
	members       map[string]struct{} // key=id
	syncInterval  time.Duration       // ensure membership
	mtx           sync.Mutex          // local mutex
	active        atomic.Int32        // 1=running, 0=off
	logger        *log.Logger         // internal logger
}

// String implements the Stringer interface.
func (op *Op) String() string { return op.HostPort() }

// HostPort returns the host:port (or name) of this instance.
func (op *Op) HostPort() string { return op.hostPort }

// Name is the same as HostPort.
func (op *Op) Name() string { return op.HostPort() }

// IsRunning returns true if Op is already running.
func (op *Op) IsRunning() bool { return op.active.Load() == 1 }

// HasLock returns true if this node is the leader, along with its fencing token.
func (op *Op) HasLock() (bool, uint64) {
	s := op.currentLeaderState.Load()
	if s == nil {
		return false, 0
	}
	state := s.(LeaderState)
	return state.Leader, uint64(state.Token)
}

// Leader returns the current leader's ID from the PostgreSQL lock table.
func (op *Op) Leader() (string, error) {
	if op.db == nil {
		return "", ErrNotRunning
	}

	var leader string
	q := fmt.Sprintf("SELECT owner FROM %s WHERE name = $1 AND lease_until > 0", op.lockTable)
	err := op.db.QueryRowContext(context.Background(), q, op.lockName).Scan(&leader)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoLeader
	}
	if err != nil {
		return "", err
	}
	return leader, nil
}

// Run starts the main handler. It blocks until ctx is cancelled,
// optionally sending an error message to done when finished.
func (op *Op) Run(ctx context.Context, done ...chan error) error {
	var err error
	defer func(e *error) {
		if len(done) > 0 {
			done[0] <- *e
		}
	}(&err)

	if op.db == nil {
		err = fmt.Errorf("hedge: sql.DB cannot be nil")
		return err
	}

	for _, v := range []struct {
		name string
		val  string
	}{
		{"SpindleTable", op.lockTable},
		{"SpindleLockName", op.lockName},
	} {
		if v.val == "" {
			err = fmt.Errorf("hedge: %v cannot be empty", v.name)
			return err
		}
	}

	// Setup our server for our internal protocol.
	addr, err := net.ResolveTCPAddr("tcp4", op.hostPort)
	if err != nil {
		return err
	}

	var exitedTCP atomic.Int32
	doneTCP := make(chan error, 1)

	tl, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return err
	}

	op.logger.Printf("tcp: listen on %v", op.hostPort)

	go func() {
		defer func() { doneTCP <- nil }()
		for {
			conn, err := tl.Accept()
			if exitedTCP.Load() == 1 {
				return
			}

			if err != nil {
				op.logger.Printf("Accept failed: %v", err)
				return
			}

			if ctx.Err() != nil {
				op.logger.Printf("cancelled: %v", ctx.Err())
				return
			}

			go handleMsg(ctx, op, conn)
		}
	}()

	gl, err := net.Listen("tcp", op.grpcHostPort)
	if err != nil {
		exitedTCP.Store(1)
		tl.Close()
		return err
	}

	defer gl.Close()
	op.logger.Printf("grpc: listen on %v", op.grpcHostPort)

	gs := grpc.NewServer()
	svc := &service{op: op}
	pb.RegisterHedgeServer(gs, svc)
	reflection.Register(gs)
	go gs.Serve(gl)

	if !strings.HasPrefix(op.lockName, "hedge/spindle/lockname/") {
		op.lockName = fmt.Sprintf("hedge/spindle/lockname/%v", op.lockName)
	}

	spindleOpts := []spindle.Option{
		spindle.WithDuration(op.lockTimeout),
		spindle.WithId(op.hostPort),
		spindle.WithEnsureTable(op.ensureTable),
		spindle.WithLeaderCallback(op.cbLeaderData,
			func(lctx context.Context, state spindle.LeaderState) {
				hs := LeaderState{
					Data:   state.Data,
					Leader: state.Leader,
					Token:  state.Token,
				}
				op.currentLeaderState.Store(hs)
				if op.cbLeader != nil {
					op.cbLeader(lctx, hs)
				}
			},
		),
		spindle.WithLogger(op.logger),
		spindle.WithDebug(true),
	}
	if op.clock != nil {
		spindleOpts = append(spindleOpts, spindle.WithClock(op.clock))
	}

	l, err := spindle.New(op.db, op.lockTable, op.lockName, spindleOpts...)
	if err != nil {
		exitedTCP.Store(1)
		tl.Close()
		gs.GracefulStop()
		return err
	}
	op.Lock = l

	spindleDone := make(chan error, 1)
	ctxSpindle, cancel := context.WithCancel(context.Background())
	op.Lock.Run(ctxSpindle, spindleDone)
	defer func() {
		cancel()
		<-spindleDone
	}()

	// Start tracking online members.
	op.addMember(op.hostPort)
	membersDone := make(chan error, 1)
	ctxMembers := cctx(ctx)
	first := make(chan struct{}, 1)
	first <- struct{}{}
	ticker := time.NewTicker(op.syncInterval)
	defer func() {
		ticker.Stop()
		<-membersDone
	}()

	go func() {
		var active atomic.Int32
		fnEnsureMembers := func() {
			active.Store(1)
			defer active.Store(0)
			ch := make(chan *string)
			emdone := make(chan struct{}, 1)
			todel := []string{}
			go func() {
				for {
					m := <-ch
					switch m {
					case nil:
						emdone <- struct{}{}
						return
					default:
						todel = append(todel, *m)
					}
				}
			}()

			var w sync.WaitGroup
			allm := op.getMembers()
			oldallm := make(map[string]struct{})
			maps.Copy(oldallm, allm)

			for k := range allm {
				w.Add(1)
				go func(id string) {
					defer w.Done()
					timeout := time.Second * 5
					conn, err := net.DialTimeout("tcp", id, timeout)
					if err != nil {
						ch <- &id
						return
					}

					defer conn.Close()
					var sb strings.Builder
					fmt.Fprintf(&sb, "%s\n", CmdPing)
					r, err := op.send(conn, sb.String())
					if err != nil {
						ch <- &id
						return
					}

					if r != CmdAck {
						ch <- &id
					}
				}(k)
			}

			w.Wait()
			ch <- nil
			<-emdone
			for _, rm := range todel {
				if rm != "" {
					op.logger.Printf("[leader] delete %v", rm)
					op.delMember(rm)
				}
			}

			newallm := op.getMembers()
			if len(oldallm) != len(newallm) && op.fnMemberChanged != nil {
				diff := len(newallm) - len(oldallm)
				op.fnMemberChanged(op.fnMemChangedData, []byte(fmt.Sprintf("%v", diff)))
			}

			// Broadcast active members to all.
			for k := range newallm {
				w.Add(1)
				go func(id string) {
					defer w.Done()
					timeout := time.Second * 5
					conn, err := net.DialTimeout("tcp", id, timeout)
					if err != nil {
						return
					}

					defer conn.Close()
					var sb strings.Builder
					fmt.Fprintf(&sb, "%s %s\n", CmdMembers, op.encodeMembers())
					op.send(conn, sb.String())
				}(k)
			}

			w.Wait()
		}

		var hbactive atomic.Int32
		fnHeartbeat := func() {
			hbactive.Store(1)
			defer hbactive.Store(0)
			lconn, err := op.getLeaderConn(ctx)
			if err != nil {
				return
			}

			if lconn != nil {
				defer lconn.Close()
			}

			var sb strings.Builder
			fmt.Fprintf(&sb, "%s %s\n", CmdPing, op.hostPort)
			r, err := op.send(lconn, sb.String())
			if err != nil {
				return
			}

			b, _ := base64.StdEncoding.DecodeString(r)
			var allm map[string]struct{}
			if err := json.Unmarshal(b, &allm); err == nil && allm != nil {
				op.setMembers(allm)
			}
		}

		for {
			select {
			case <-ctxMembers.Done():
				membersDone <- nil
				return
			case <-first:
			case <-ticker.C:
			}

			if op.fnBroadcast == nil {
				op.logger.Println("no broadcast support")
				membersDone <- nil
				return
			}

			if hbactive.Load() == 0 {
				go fnHeartbeat()
			}

			if hl, _ := op.HasLock(); !hl {
				continue
			}

			if active.Load() == 0 {
				go fnEnsureMembers()
			}
		}
	}()

	op.active.Store(1)
	defer op.active.Store(0)

	<-ctx.Done()

	exitedTCP.Store(1)
	tl.Close()

	if op.pool != nil {
		op.pool.closeAll()
	}

	gs.GracefulStop()
	return nil
}

// Send sends msg to the current leader. Any node can send messages,
// including the leader itself (send to self). It blocks until it receives
// the reply from the leader's message handler.
func (op *Op) Send(ctx context.Context, msg []byte) ([]byte, error) {
	conn, err := op.getLeaderConn(ctx)
	if err != nil {
		return nil, err
	}

	if conn != nil {
		defer conn.Close()
	}

	enc := base64.StdEncoding.EncodeToString(msg)
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %s\n", CmdSend, enc)
	reply, err := op.send(conn, sb.String())
	if err != nil {
		return nil, err
	}

	switch {
	case strings.HasPrefix(reply, CmdAck): // expect "ACK base64(reply)"
		ss := strings.Split(reply, " ")
		if len(ss) > 1 {
			return base64.StdEncoding.DecodeString(ss[1])
		}
	}

	// If not ACK, then the whole reply is an error string.
	b, _ := base64.StdEncoding.DecodeString(reply)
	return nil, fmt.Errorf("%v", string(b))
}

type StreamToLeaderOutput struct {
	In  chan *StreamMessage `json:"in"`
	Out chan *StreamMessage `json:"out"`
}

// StreamToLeader returns input and output channels for streaming to the leader.
// Send request messages to In, close In, then read replies from Out. Out is
// closed automatically when done.
func (op *Op) StreamToLeader(ctx context.Context) (*StreamToLeaderOutput, error) {
	if op.leaderStreamIn == nil || op.leaderStreamOut == nil {
		return nil, fmt.Errorf("hedge: input/output channel(s) cannot be nil")
	}

	conn, err := op.getLeaderGrpcConn(ctx)
	if err != nil {
		return nil, err
	}

	client := pb.NewHedgeClient(conn)
	stream, err := client.Send(ctx)
	if err != nil {
		conn.Close()
		return nil, err
	}

	keyId := "id"
	id := uuid.NewString()
	reply := make(chan error)
	ret := StreamToLeaderOutput{
		In:  make(chan *StreamMessage),
		Out: make(chan *StreamMessage),
	}

	go func() {
		var err error
		for m := range ret.In {
			if m.Payload.Meta == nil {
				m.Payload.Meta = map[string]string{keyId: id}
			} else {
				if _, ok := m.Payload.Meta[keyId]; !ok {
					m.Payload.Meta[keyId] = id
				}
			}

			err = stream.Send(m.Payload)
			if err != nil {
				break
			}
		}

		stream.CloseSend()
		reply <- err
	}()

	go func() {
		defer func() {
			close(ret.Out)
			conn.Close()
		}()

		err := <-reply
		if err != nil {
			ret.Out <- &StreamMessage{Error: err}
			return
		}

		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				return
			}
			if err != nil {
				ret.Out <- &StreamMessage{Error: err}
				return
			}

			ret.Out <- &StreamMessage{Payload: resp}
		}
	}()

	return &ret, nil
}

type BroadcastOutput struct {
	Id    string `json:"id,omitempty"`
	Reply []byte `json:"reply,omitempty"`
	Error error  `json:"error,omitempty"`
}

type BroadcastArgs struct {
	SkipSelf   bool // if true, skip broadcasting to self
	Out        chan BroadcastOutput
	OnlySendTo []string      // if set, only send to these member(s)
	Timeout    time.Duration // per-node round-trip timeout (dial + send + recv); defaults to 5s (or WithBroadcastTimeout)
}

// Broadcast sends msg to all tracked nodes (best-effort). If args[0].Out is set,
// replies are streamed to that channel and Out is closed when all nodes finish.
func (op *Op) Broadcast(ctx context.Context, msg []byte, args ...BroadcastArgs) []BroadcastOutput {
	if op.active.Load() != 1 || op.fnBroadcast == nil {
		return nil
	}

	var stream bool
	outs := []BroadcastOutput{}
	var w sync.WaitGroup
	var outch chan BroadcastOutput
	members := op.getMembers()
	if len(args) > 0 && args[0].SkipSelf {
		delete(members, op.Name())
	}

	if len(args) > 0 && len(args[0].OnlySendTo) > 0 {
		filtered := make(map[string]struct{})
		for _, v := range args[0].OnlySendTo {
			if _, ok := members[v]; ok {
				filtered[v] = struct{}{}
			}
		}
		members = filtered
	}

	switch {
	case len(args) > 0 && args[0].Out != nil:
		outch = args[0].Out
		stream = true
	default:
		outch = make(chan BroadcastOutput, len(members))
	}

	timeout := op.broadcastTimeout
	if len(args) > 0 && args[0].Timeout > 0 {
		timeout = args[0].Timeout
	}

	payload := fmt.Sprintf("%s %s\n", CmdBroadcast, base64.StdEncoding.EncodeToString(msg))

	for k := range members {
		w.Add(1)
		go func(id string) {
			defer w.Done()
			reply, err := op.broadcastTo(ctx, id, payload, timeout)
			if err != nil {
				outch <- BroadcastOutput{Id: id, Error: err}
				return
			}

			switch {
			case strings.HasPrefix(reply, CmdAck): // expect "ACK base64(reply)"
				ss := strings.Split(reply, " ")
				if len(ss) > 1 {
					r, e := base64.StdEncoding.DecodeString(ss[1])
					outch <- BroadcastOutput{Id: id, Reply: r, Error: e}
					return
				}
			}

			// If not ACK, then the whole reply is an error string.
			r, _ := base64.StdEncoding.DecodeString(reply)
			outch <- BroadcastOutput{Id: id, Error: fmt.Errorf("%v", string(r))}
		}(k)
	}

	done := make(chan struct{})
	go func() { w.Wait(); close(done) }()

	if stream {
		<-done
		close(args[0].Out)
		return outs
	}

	for len(outs) < len(members) {
		select {
		case o := <-outch:
			outs = append(outs, o)
		case <-done:
			for len(outch) > 0 {
				outs = append(outs, <-outch)
			}
			return outs
		case <-ctx.Done():
			for len(outch) > 0 {
				outs = append(outs, <-outch)
			}
			return outs
		}
	}

	return outs
}

type StreamBroadcastArgs struct {
	SkipSelf bool // if true, skip broadcasting to self
}

type StreamBroadcastOutput struct {
	In   chan *StreamMessage
	Outs map[string]chan *StreamMessage
}

// StreamBroadcast returns input and output channels for streaming broadcasts.
func (op *Op) StreamBroadcast(ctx context.Context, args ...StreamBroadcastArgs) (*StreamBroadcastOutput, error) {
	if op.active.Load() != 1 {
		return nil, nil
	}

	members := op.getMembers()
	if len(args) > 0 && args[0].SkipSelf {
		delete(members, op.Name())
	}

	ret := StreamBroadcastOutput{
		In:   make(chan *StreamMessage),
		Outs: make(map[string]chan *StreamMessage),
	}

	_, gp, _ := net.SplitHostPort(op.grpcHostPort)
	conns := make(map[string]*grpc.ClientConn)
	streams := make(map[string]pb.Hedge_BroadcastClient)
	for k := range members {
		h, _, _ := net.SplitHostPort(k)
		gHostPort := net.JoinHostPort(h, gp)

		var opts []grpc.DialOption
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		lconn, err := grpc.NewClient(gHostPort, opts...)
		if err != nil {
			for _, c := range conns {
				c.Close()
			}
			return nil, err
		}

		conns[k] = lconn
		client := pb.NewHedgeClient(lconn)
		stream, err := client.Broadcast(ctx)
		if err != nil {
			continue
		}

		streams[gHostPort] = stream
		ret.Outs[gHostPort] = make(chan *StreamMessage)
	}

	keyId := "id"
	id := uuid.NewString()
	reply := make(chan error)

	go func() {
		for m := range ret.In {
			if m.Payload.Meta == nil {
				m.Payload.Meta = map[string]string{keyId: id}
			} else {
				if _, ok := m.Payload.Meta[keyId]; !ok {
					m.Payload.Meta[keyId] = id
				}
			}

			for _, v := range streams {
				v.Send(m.Payload)
			}
		}

		for _, v := range streams {
			v.CloseSend()
		}

		reply <- nil
	}()

	go func() {
		defer func() {
			for _, v := range ret.Outs {
				close(v)
			}

			for _, v := range conns {
				v.Close()
			}
		}()

		<-reply

		var w sync.WaitGroup
		for k, v := range streams {
			w.Add(1)
			go func(node string, stream pb.Hedge_BroadcastClient) {
				defer w.Done()
				for {
					resp, err := stream.Recv()
					if err == io.EOF {
						return
					}
					if err != nil {
						ret.Outs[node] <- &StreamMessage{Error: err}
						return
					}

					ret.Outs[node] <- &StreamMessage{Payload: resp}
				}
			}(k, v)
		}

		w.Wait()
	}()

	return &ret, nil
}

// Members returns a list of members in the cluster/group.
func (op *Op) Members() []string {
	members := []string{}
	m := op.getMembers()
	for k := range m {
		members = append(members, k)
	}

	return members
}

// sendCtx writes msg and reads the reply on conn, bounding the whole round trip
// (Write + ReadString) with a deadline: the sooner of timeout-from-now and the
// caller ctx's deadline, if any. The deadline is cleared before returning so a
// healthy conn can go back to the pool without a stale deadline.
func (op *Op) sendCtx(ctx context.Context, conn net.Conn, msg string, timeout time.Duration) (string, error) {
	if conn == nil {
		return "", ErrInvalidConn
	}

	dl := time.Now().Add(timeout)
	if cdl, ok := ctx.Deadline(); ok && cdl.Before(dl) {
		dl = cdl
	}

	conn.SetDeadline(dl)
	defer conn.SetDeadline(time.Time{})
	return op.send(conn, msg)
}

// broadcastTo sends payload to member id over a pooled (or freshly dialed)
// connection and returns the raw reply. On any write/read/deadline error the conn
// is discarded. If the first attempt used a reused pooled conn, a single retry
// on a fresh connection is attempted.
func (op *Op) broadcastTo(ctx context.Context, id, payload string, timeout time.Duration) (string, error) {
	conn, reused, err := op.pool.get(ctx, id, timeout)
	if err != nil {
		return "", err
	}

	reply, err := op.sendCtx(ctx, conn, payload, timeout)
	if err == nil {
		op.pool.put(id, conn)
		return reply, nil
	}

	op.pool.discard(conn)
	if !reused {
		return "", err
	}

	conn, _, err = op.pool.get(ctx, id, timeout)
	if err != nil {
		return "", err
	}

	reply, err = op.sendCtx(ctx, conn, payload, timeout)
	if err != nil {
		op.pool.discard(conn)
		return "", err
	}

	op.pool.put(id, conn)
	return reply, nil
}

func (op *Op) send(conn net.Conn, msg string) (string, error) {
	if conn == nil {
		return "", ErrInvalidConn
	}

	_, err := conn.Write([]byte(msg))
	if err != nil {
		return "", err
	}

	return op.recv(conn)
}

func (op *Op) recv(conn net.Conn) (string, error) {
	if conn == nil {
		return "", ErrInvalidConn
	}

	buffer, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", err
	}

	var reply string
	if buffer != "" {
		reply = buffer[:len(buffer)-1]
	}

	return reply, nil
}

func (op *Op) buildAckReply(err error) string {
	var sb strings.Builder
	if err != nil {
		ee := base64.StdEncoding.EncodeToString([]byte(err.Error()))
		fmt.Fprintf(&sb, "%s %s\n", CmdAck, ee)
		return sb.String()
	}
	fmt.Fprintf(&sb, "%s\n", CmdAck)
	return sb.String()
}

func (op *Op) getLeaderConn(ctx context.Context) (net.Conn, error) {
	var conn net.Conn
	var err error
	subctx := context.WithValue(ctx, struct{}{}, nil)
	first := make(chan struct{}, 1)
	first <- struct{}{}
	tcnt, tlimit := int64(0), op.lockTimeout
	ticker := time.NewTicker(time.Second * 2)
	defer ticker.Stop()

	var active atomic.Int32
	getConn := func() (net.Conn, error) {
		active.Store(1)
		defer active.Store(0)
		timeout := time.Second * 5
		leader, err := op.Leader()
		if err != nil {
			return nil, err
		}

		if leader == "" {
			return nil, ErrNoLeader
		}

		lconn, err := net.DialTimeout("tcp", leader, timeout)
		if err != nil {
			return nil, err
		}

		defer lconn.Close()
		var sb strings.Builder
		fmt.Fprintf(&sb, "%s\n", CmdLeader)
		reply, err := op.send(lconn, sb.String())
		if err != nil {
			return nil, err
		}

		if !strings.HasPrefix(reply, CmdAck) {
			return nil, ErrNoLeader
		}

		return net.DialTimeout("tcp", leader, timeout)
	}

	type connT struct {
		conn net.Conn
		err  error
	}

	for {
		select {
		case <-subctx.Done():
			return nil, context.Canceled
		case <-first:
		case <-ticker.C:
		}

		if active.Load() == 1 {
			continue
		}

		ch := make(chan connT, 1)
		go func() {
			c, e := getConn()
			ch <- connT{c, e}
		}()

		res := <-ch
		conn = res.conn
		err = res.err

		tcnt++
		if err == nil || (tcnt > tlimit) {
			break
		}
	}

	return conn, err
}

func (op *Op) getLeaderGrpcConn(ctx context.Context) (*grpc.ClientConn, error) {
	var conn *grpc.ClientConn
	var err error
	subctx := context.WithValue(ctx, struct{}{}, nil)
	first := make(chan struct{}, 1)
	first <- struct{}{}
	tcnt, tlimit := int64(0), op.lockTimeout
	ticker := time.NewTicker(time.Second * 2)
	defer ticker.Stop()

	var active atomic.Int32
	getConn := func() (*grpc.ClientConn, error) {
		active.Store(1)
		defer active.Store(0)
		leader, err := op.Leader()
		if err != nil {
			return nil, err
		}

		if leader == "" {
			return nil, ErrNoLeader
		}

		h, _, _ := net.SplitHostPort(leader)
		_, gp, _ := net.SplitHostPort(op.grpcHostPort)
		gleader := net.JoinHostPort(h, gp)

		var opts []grpc.DialOption
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		lconn, err := grpc.NewClient(gleader, opts...)
		if err != nil {
			return nil, err
		}

		return lconn, nil
	}

	type connT struct {
		conn *grpc.ClientConn
		err  error
	}

	for {
		select {
		case <-subctx.Done():
			return nil, context.Canceled
		case <-first:
		case <-ticker.C:
		}

		if active.Load() == 1 {
			continue
		}

		ch := make(chan connT, 1)
		go func() {
			c, e := getConn()
			ch <- connT{c, e}
		}()

		res := <-ch
		conn = res.conn
		err = res.err

		tcnt++
		if err == nil || (tcnt > tlimit) {
			break
		}
	}

	return conn, err
}

func (op *Op) getMembers() map[string]struct{} {
	op.mtx.Lock()
	copy := make(map[string]struct{})
	maps.Copy(copy, op.members)
	op.mtx.Unlock()
	return copy
}

func (op *Op) encodeMembers() string {
	op.mtx.Lock()
	defer op.mtx.Unlock()
	b, _ := json.Marshal(op.members)
	return base64.StdEncoding.EncodeToString(b)
}

func (op *Op) setMembers(m map[string]struct{}) {
	op.mtx.Lock()
	defer op.mtx.Unlock()
	op.members = m
}

func (op *Op) addMember(id string) {
	op.mtx.Lock()
	defer op.mtx.Unlock()
	op.members[id] = struct{}{}
}

func (op *Op) delMember(id string) {
	op.mtx.Lock()
	delete(op.members, id)
	op.mtx.Unlock()

	// Drop any pooled connections to the departed peer (rollout or scale-down).
	if op.pool != nil {
		op.pool.remove(id)
	}
}

// New creates an instance of Op. hostPort can be in "ip:port" format, ":port" format
// (in which case the IP part is resolved internally), or empty (port 8080). lockTable
// and lockName identify the PostgreSQL lock table and lock key used by spindle-cb.
func New(db *sql.DB, hostPort, lockTable, lockName string, opts ...Option) *Op {
	op := &Op{
		hostPort:          hostPort,
		db:                db,
		lockTable:         lockTable,
		lockName:          lockName,
		members:           make(map[string]struct{}),
		Lock:              &spindle.Lock{},
		broadcastPoolSize: defaultBroadcastPoolSize,
		broadcastTimeout:  defaultBroadcastTimeout,
	}

	for _, opt := range opts {
		opt.Apply(op)
	}

	op.pool = newConnPool(op.broadcastPoolSize)

	host, port, _ := net.SplitHostPort(op.hostPort)
	switch {
	case host == "" && port != "":
		list, _ := memberlist.Create(memberlist.DefaultLANConfig())
		localNode := list.LocalNode()
		lh, _, _ := net.SplitHostPort(localNode.Address())
		op.hostPort = net.JoinHostPort(lh, port)
		list.Shutdown()
	case host == "" && port == "":
		list, _ := memberlist.Create(memberlist.DefaultLANConfig())
		localNode := list.LocalNode()
		lh, _, _ := net.SplitHostPort(localNode.Address())
		op.hostPort = net.JoinHostPort(lh, "8080")
		list.Shutdown()
	}

	// Our gRPC host:port defaults to host:port+1.
	if op.grpcHostPort == "" {
		host, port, _ := net.SplitHostPort(op.hostPort)
		pi, _ := strconv.Atoi(port)
		op.grpcHostPort = net.JoinHostPort(host, fmt.Sprintf("%v", pi+1))
	}

	switch {
	case op.lockTimeout == 0:
		op.lockTimeout = 30 // default 30s
	case op.lockTimeout < 5:
		op.lockTimeout = 5 // minimum 5s
	}

	switch {
	case op.syncInterval == 0:
		op.syncInterval = time.Second * 30 // default
	case op.syncInterval < (time.Second * 2):
		op.syncInterval = time.Second * 2 // minimum
	}

	if op.logger == nil {
		prefix := fmt.Sprintf("[hedge/%v] ", op.hostPort)
		op.logger = log.New(os.Stdout, prefix, log.LstdFlags)
	}

	return op
}

type SendToLeaderArgs struct {
	// Number of retry attempts to contact the leader.
	// Defaults to 10. If negative, retries forever.
	Retries int
}

// SendToLeader is a wrapper around Op.Send() with builtin retry and backoff.
func SendToLeader(ctx context.Context, op *Op, m []byte, args ...*SendToLeaderArgs) ([]byte, error) {
	if op == nil {
		return nil, fmt.Errorf("hedge: op cannot be nil")
	}

	retries := 10
	if len(args) > 0 && args[0] != nil {
		retries = args[0].Retries
	}

	if retries == 0 {
		retries = 10
	}

	result := make(chan []byte, 1)
	done := make(chan error, 1)
	go func() {
		var err error
		var res []byte
		defer func(b *[]byte, e *error) {
			result <- *b
			done <- *e
		}(&res, &err)

		bo := gaxv2.Backoff{
			Max: time.Minute,
		}

		var i int
		for {
			if i >= retries && retries >= 0 {
				break
			}

			if !op.IsRunning() {
				time.Sleep(bo.Pause())
			}

			if retries >= 0 {
				i++
			}
		}

		i = 0
		for {
			if i >= retries && retries >= 0 {
				err = fmt.Errorf("hedge: retries exhausted")
				return
			}

			var r []byte
			r, err = op.Send(ctx, m)
			if err != nil {
				time.Sleep(bo.Pause())
			} else {
				res = r
				return
			}

			if retries >= 0 {
				i++
			}
		}
	}()

	for {
		select {
		case e := <-done:
			return <-result, e
		case <-ctx.Done():
			return nil, context.Canceled
		}
	}
}
