package cluster

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

// Workload is deliberately reachable only through its local agent.
func Workload(ctx context.Context) error {
	port, _ := strconv.Atoi(os.Getenv("PORT"))
	if port < 1 {
		return fmt.Errorf("PORT is required")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if parent, _ := strconv.Atoi(os.Getenv("PARENT_PID")); parent > 1 {
		go func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if syscall.Kill(parent, 0) != nil || os.Getppid() != parent {
						cancel()
						return
					}
				}
			}
		}()
	}
	var inflight atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		Reply(w, 200, map[string]any{"ok": true, "inflight": inflight.Load()})
	})
	mux.HandleFunc("GET /work", func(w http.ResponseWriter, r *http.Request) {
		ms := 100
		if s := r.URL.Query().Get("ms"); s != "" {
			n, e := strconv.Atoi(s)
			if e != nil || n < 0 || n > 5000 {
				http.Error(w, "ms must be 0..5000", 400)
				return
			}
			ms = n
		}
		inflight.Add(1)
		defer inflight.Add(-1)
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		Reply(w, 200, map[string]any{"replica_id": os.Getenv("REPLICA_ID"), "node_id": os.Getenv("NODE_ID"), "duration_ms": ms})
	})
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	return serve(ctx, &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}, l)
}
func serve(ctx context.Context, s *http.Server, l net.Listener) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			c, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			_ = s.Shutdown(c)
			_ = s.Close()
		case <-done:
		}
	}()
	err := s.Serve(l)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
