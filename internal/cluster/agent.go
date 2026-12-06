package cluster

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type AgentConfig struct{ ID, Listen, Advertise, Controller, Token, Executable string }
type process struct {
	replica Replica
	cmd     *exec.Cmd
	done    chan struct{}
}
type Agent struct {
	cfg     AgentConfig
	mu      sync.Mutex
	procs   map[string]*process
	client  *http.Client
	closing bool
}
type StartRequest struct {
	ID      string `json:"id"`
	Service string `json:"service"`
	Launch  Launch `json:"launch"`
}

func NewAgent(cfg AgentConfig) *Agent {
	return &Agent{cfg: cfg, procs: map[string]*process{}, client: &http.Client{Timeout: 700 * time.Millisecond}}
}
func (a *Agent) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /replicas", func(w http.ResponseWriter, r *http.Request) { Reply(w, 200, a.snapshot(r.Context())) })
	m.HandleFunc("POST /replicas", func(w http.ResponseWriter, r *http.Request) {
		var req StartRequest
		if err := decode(r, &req); err != nil {
			fail(w, 400, err)
			return
		}
		rep, err := a.start(req)
		if err != nil {
			fail(w, 400, err)
			return
		}
		Reply(w, 201, rep)
	})
	m.HandleFunc("DELETE /replicas/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.stop(r.PathValue("id"))
		Reply(w, 200, map[string]bool{"ok": true})
	})
	m.HandleFunc("/invoke/{id}/{path...}", a.proxy)
	return guard(a.cfg.Token, m)
}
func (a *Agent) start(req StartRequest) (Replica, error) {
	if !validName(req.ID) || !validName(req.Service) {
		return Replica{}, errors.New("invalid replica or service ID")
	}
	requested, err := filepath.EvalSymlinks(req.Launch.Executable)
	if err != nil {
		return Replica{}, err
	}
	allowed, err := filepath.EvalSymlinks(a.cfg.Executable)
	if err != nil || requested != allowed {
		return Replica{}, errors.New("executable is not allowlisted")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return Replica{}, errors.New("agent is stopping")
	}
	if p, ok := a.procs[req.ID]; ok {
		return p.replica, nil
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Replica{}, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	cmd := exec.Command(requested, req.Launch.Args...)
	// Only explicitly supplied environment is inherited; no agent token reaches children.
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	for k, v := range req.Launch.Env {
		if k != "PORT" && k != "REPLICA_ID" && k != "NODE_ID" && k != "PARENT_PID" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, fmt.Sprintf("PORT=%d", port), "REPLICA_ID="+req.ID, "NODE_ID="+a.cfg.ID, fmt.Sprintf("PARENT_PID=%d", os.Getpid()))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return Replica{}, err
	}
	p := &process{replica: Replica{ID: req.ID, Service: req.Service, Port: port, PID: cmd.Process.Pid, Started: time.Now()}, cmd: cmd, done: make(chan struct{})}
	a.procs[req.ID] = p
	go func() {
		err := cmd.Wait()
		a.mu.Lock()
		if a.procs[req.ID] == p {
			delete(a.procs, req.ID)
		}
		a.mu.Unlock()
		close(p.done)
		log.Printf("replica %s exited: %v", req.ID, err)
	}()
	return p.replica, nil
}
func (a *Agent) stop(id string) {
	a.mu.Lock()
	p := a.procs[id]
	a.mu.Unlock()
	if p == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(8 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}
func (a *Agent) snapshot(ctx context.Context) []Replica {
	a.mu.Lock()
	reps := make([]Replica, 0, len(a.procs))
	for _, p := range a.procs {
		reps = append(reps, p.replica)
	}
	a.mu.Unlock()
	var wg sync.WaitGroup
	for i := range reps {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			reps[i].Uptime = time.Since(reps[i].Started).Seconds()
			var h struct {
				OK       bool `json:"ok"`
				Inflight int  `json:"inflight"`
			}
			err := rpc(ctx, a.client, "GET", fmt.Sprintf("http://127.0.0.1:%d/health", reps[i].Port), "", nil, &h)
			reps[i].Healthy = err == nil && h.OK
			reps[i].Inflight = h.Inflight
		}(i)
	}
	wg.Wait()
	return reps
}
func (a *Agent) proxy(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	p := a.procs[r.PathValue("id")]
	a.mu.Unlock()
	if p == nil {
		http.NotFound(w, r)
		return
	}
	target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", p.replica.Port))
	proxy := httputil.NewSingleHostReverseProxy(target)
	original := proxy.Director
	proxy.Director = func(req *http.Request) {
		original(req)
		req.URL.Path = "/" + r.PathValue("path")
		req.URL.RawPath = ""
		req.Header.Del("Authorization")
	}
	proxy.Transport = proxyTransport
	proxy.ServeHTTP(w, r)
}
func (a *Agent) Run(ctx context.Context) error {
	l, err := net.Listen("tcp", a.cfg.Listen)
	if err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			err := rpc(ctx, &http.Client{Timeout: 2 * time.Second}, "POST", a.cfg.Controller+"/nodes", a.cfg.Token, Node{a.cfg.ID, a.cfg.Advertise}, nil)
			if err != nil && ctx.Err() == nil {
				log.Printf("registration: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	err = serve(ctx, &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}, l)
	a.mu.Lock()
	a.closing = true
	ids := make([]string, 0, len(a.procs))
	for id := range a.procs {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) { defer wg.Done(); a.stop(id) }(id)
	}
	wg.Wait()
	return err
}
