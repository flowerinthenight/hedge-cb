package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/flowerinthenight/hedge-cb"
	pb "github.com/flowerinthenight/hedge-proto"
	_ "github.com/jackc/pgx/v5/stdlib"
)

var (
	dbstr     = flag.String("db", "", "sample fmt: postgres://user:pass@loc.rds.amazonaws.com:5432/db")
	lockName  = flag.String("lockname", "hedge-demo-group", "lock name, common to all instances")
	lockTable = flag.String("locktable", "locktable", "see https://github.com/flowerinthenight/spindle-cb for more info")
)

func main() {
	flag.Parse()
	ctx, cancel := context.WithCancel(context.Background())
	db, err := sql.Open("pgx", *dbstr)
	if err != nil {
		log.Println("Open failed:", err)
		return
	}

	defer db.Close()
	if err := db.Ping(); err != nil {
		log.Println("Ping failed:", err)
	} else {
		log.Println("PING!")
	}

	ldrIn := make(chan *hedge.StreamMessage)
	ldrOut := make(chan *hedge.StreamMessage)
	go func(_ctx context.Context) {
		for {
			select {
			case <-_ctx.Done():
				return
			case m := <-ldrIn:
				b, _ := json.Marshal(m)
				slog.Info("input stream:", "val", string(b))
				ldrOut <- &hedge.StreamMessage{Payload: &pb.Payload{Data: []byte("one")}}
				ldrOut <- &hedge.StreamMessage{Payload: &pb.Payload{Data: []byte("two")}}
				ldrOut <- nil
			}
		}
	}(context.WithValue(ctx, struct{}{}, nil))

	bcastIn := make(chan *hedge.StreamMessage)
	bcastOut := make(chan *hedge.StreamMessage)
	host, _ := os.Hostname()
	go func(_ctx context.Context) {
		for {
			select {
			case <-_ctx.Done():
				return
			case m := <-bcastIn:
				slog.Info("input stream:", "val", string(m.Payload.Data))
				bcastOut <- &hedge.StreamMessage{Payload: &pb.Payload{Data: []byte("1_" + host)}}
				bcastOut <- &hedge.StreamMessage{Payload: &pb.Payload{Data: []byte("2_" + host)}}
				bcastOut <- nil
			}
		}
	}(context.WithValue(ctx, struct{}{}, nil))

	op := hedge.New(db, ":8080", *lockTable, *lockName,
		hedge.WithDuration(10),
		hedge.WithGroupSyncInterval(time.Second*5),
		hedge.WithEnsureTable(true),
		hedge.WithLeaderCallback(nil, func(lctx context.Context, state hedge.LeaderState) {
			log.Printf("leader callback: leader=%v token=%d", state.Leader, state.Token)
		}),
		hedge.WithLeaderHandler(
			nil,
			func(data any, msg []byte) ([]byte, error) {
				op := data.(*hedge.Op)
				hostname, _ := os.Hostname()
				name := fmt.Sprintf("%v/%v", hostname, op.Name())
				log.Println("[send] received:", string(msg))
				reply := fmt.Sprintf("leader [%v] received the message [%v] on %v",
					name, string(msg), time.Now().Format(time.RFC3339))
				return []byte(reply), nil
			},
		),
		hedge.WithBroadcastHandler(
			nil,
			func(data any, msg []byte) ([]byte, error) {
				op := data.(*hedge.Op)
				hostname, _ := os.Hostname()
				name := fmt.Sprintf("%v/%v", hostname, op.Name())
				log.Println("[broadcast] received:", string(msg))
				reply := fmt.Sprintf("node [%v] received the broadcast message [%v] on %v",
					name, string(msg), time.Now().Format(time.RFC3339))
				return []byte(reply), nil
			},
		),
		hedge.WithLeaderStreamChannels(ldrIn, ldrOut),
		hedge.WithBroadcastStreamChannels(bcastIn, bcastOut),
	)

	log.Println(op)
	done := make(chan error, 1)
	go op.Run(ctx, done)

	mux := http.NewServeMux()
	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		hostname, _ := os.Hostname()
		msg := "hello"
		b, _ := io.ReadAll(r.Body)
		defer r.Body.Close()
		if len(string(b)) > 0 {
			msg = string(b)
		}

		log.Printf("sending %q msg to leader...", msg)
		v, err := hedge.SendToLeader(context.Background(), op, []byte(msg))
		if err != nil {
			w.Write([]byte(err.Error()))
			return
		}

		log.Printf("reply: %v", string(v))
		out := fmt.Sprintf("sender=%v, reply=%v", hostname, string(v))
		w.Write([]byte(out))
	})

	mux.HandleFunc("/streamsend", func(w http.ResponseWriter, r *http.Request) {
		ret, err := op.StreamToLeader(context.Background())
		if err != nil {
			w.Write([]byte(err.Error()))
			return
		}

		ret.In <- &hedge.StreamMessage{Payload: &pb.Payload{Data: []byte("test")}}
		close(ret.In)
		for m := range ret.Out {
			if m.Error != nil {
				slog.Error("stream error:", "err", m.Error)
				continue
			}
			slog.Info("reply:", "out", string(m.Payload.Data))
		}

		w.Write([]byte("OK"))
	})

	mux.HandleFunc("/broadcast", func(w http.ResponseWriter, r *http.Request) {
		hostname, _ := os.Hostname()
		msg := "hello"
		b, _ := io.ReadAll(r.Body)
		defer r.Body.Close()
		if len(string(b)) > 0 {
			msg = string(b)
		}

		outs := []string{}
		log.Printf("broadcast %q msg to all...", msg)
		vv := op.Broadcast(context.Background(), []byte(msg))
		for _, v := range vv {
			if v.Error != nil {
				out := fmt.Sprintf("broadcast: sender=%v, reply=%v", hostname, v.Error.Error())
				outs = append(outs, out)
			} else {
				out := fmt.Sprintf("broadcast: sender=%v, reply=%v", hostname, string(v.Reply))
				outs = append(outs, out)
			}
		}

		w.Write([]byte(strings.Join(outs, "\n")))
	})

	mux.HandleFunc("/streambroadcast", func(w http.ResponseWriter, r *http.Request) {
		ret, err := op.StreamBroadcast(context.Background())
		if err != nil {
			w.Write([]byte(err.Error()))
			return
		}

		ret.In <- &hedge.StreamMessage{Payload: &pb.Payload{Data: []byte("test")}}
		close(ret.In)

		var wg sync.WaitGroup
		for k, v := range ret.Outs {
			wg.Add(1)
			go func(node string, ch chan *hedge.StreamMessage) {
				defer wg.Done()
				for m := range ch {
					if m.Error != nil {
						slog.Error("stream error:", "node", node, "err", m.Error)
						continue
					}
					slog.Info("reply:", "node", node, "data", string(m.Payload.Data))
				}
			}(k, v)
		}

		wg.Wait()
		w.Write([]byte("OK"))
	})

	mux.HandleFunc("/members", func(w http.ResponseWriter, r *http.Request) {
		b, _ := json.Marshal(op.Members())
		w.Write(b)
	})

	s := &http.Server{Addr: ":9090", Handler: mux}
	go s.ListenAndServe()

	go func() {
		sigch := make(chan os.Signal, 1)
		signal.Notify(sigch, syscall.SIGINT, syscall.SIGTERM)
		<-sigch
		cancel()
	}()

	<-done
	s.Shutdown(ctx)
}
