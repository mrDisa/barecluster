package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var proxyTransport = &http.Transport{DialContext: (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ResponseHeaderTimeout: 10 * time.Second, MaxIdleConnsPerHost: 32}

func rpc(ctx context.Context, client *http.Client, method, endpoint, token string, body, out any) error {
	var b io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		b = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, b)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("%s: %s", res.Status, string(data))
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
	}
	return nil
}

type NodeState struct {
	Node
	Online   bool      `json:"online"`
	LastSeen time.Time `json:"last_seen"`
	Error    string    `json:"error,omitempty"`
	Replicas []Replica `json:"replicas"`
}
type diskState struct {
	Services map[string]Service `json:"services"`
	Nodes    map[string]Node    `json:"nodes"`
}
type Controller struct {
	mu          sync.Mutex
	token, file string
	services    map[string]Service
	nodes       map[string]*NodeState
	events      []Event
	lastScale   map[string]time.Time
	lowTicks    map[string]int
	client      *http.Client
	next        uint64
}

func NewController(token, file string) (*Controller, error) {
	c := &Controller{token: token, file: file, services: map[string]Service{}, nodes: map[string]*NodeState{}, lastScale: map[string]time.Time{}, lowTicks: map[string]int{}, client: &http.Client{Timeout: 2 * time.Second}}
	if file != "" {
		b, err := os.ReadFile(file)
		if err == nil {
			var d diskState
			if err = json.Unmarshal(b, &d); err != nil {
				return nil, err
			}
			if d.Services != nil {
				c.services = d.Services
			}
			for id, n := range d.Nodes {
				c.nodes[id] = &NodeState{Node: n, Replicas: []Replica{}}
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	return c, nil
}
func (c *Controller) save() error {
	if c.file == "" {
		return nil
	}
	d := diskState{Services: c.services, Nodes: map[string]Node{}}
	for id, n := range c.nodes {
		d.Nodes[id] = n.Node
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(c.file), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(c.file), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), c.file); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(c.file))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func (c *Controller) event(format string, args ...any) {
	e := Event{Time: time.Now(), Message: fmt.Sprintf(format, args...)}
	c.events = append(c.events, e)
	if len(c.events) > 100 {
		c.events = c.events[len(c.events)-100:]
	}
	log.Print(e.Message)
}
func validateService(s Service) error {
	if s.Replicas < 0 || s.Replicas > 100 {
		return errors.New("replicas must be 0..100")
	}
	if !filepath.IsAbs(s.Launch.Executable) {
		return errors.New("absolute executable path required")
	}
	a := s.AutoScale
	if a.Enabled && (a.Min < 1 || a.Max < a.Min || a.Max > 100 || a.TargetInflight < 1 || s.Replicas < a.Min || s.Replicas > a.Max) {
		return errors.New("invalid autoscale bounds or target")
	}
	return nil
}
func (c *Controller) Handler() http.Handler {
	admin := http.NewServeMux()
	admin.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		nodes := make([]NodeState, 0, len(c.nodes))
		for _, n := range c.nodes {
			nodes = append(nodes, *n)
		}
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
		// Launch configurations may contain secrets; status exposes only the desired counts.
		services := map[string]any{}
		for name, s := range c.services {
			healthy, total := 0, 0
			for _, n := range nodes {
				for _, rep := range n.Replicas {
					if rep.Service == name {
						total++
						if n.Online && rep.Healthy {
							healthy++
						}
					}
				}
			}
			services[name] = map[string]any{"desired": s.Replicas, "healthy": healthy, "observed": total, "autoscale": s.AutoScale}
		}
		Reply(w, 200, map[string]any{"services": services, "nodes": nodes, "events": c.events})
	})
	admin.HandleFunc("POST /nodes", func(w http.ResponseWriter, r *http.Request) {
		var n Node
		if err := decode(r, &n); err != nil {
			fail(w, 400, err)
			return
		}
		u, err := url.Parse(n.URL)
		if err != nil || !validName(n.ID) || u.Scheme != "http" || u.Hostname() == "" || u.Port() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
			fail(w, 400, errors.New("node requires valid ID and http://host:port URL"))
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		old := c.nodes[n.ID]
		if old != nil && old.URL == n.URL {
			Reply(w, 200, n)
			return
		}
		c.nodes[n.ID] = &NodeState{Node: n, Replicas: []Replica{}}
		if err = c.save(); err != nil {
			if old != nil {
				c.nodes[n.ID] = old
			} else {
				delete(c.nodes, n.ID)
			}
			fail(w, 500, err)
			return
		}
		c.event("node %s registered", n.ID)
		Reply(w, 201, n)
	})
	admin.HandleFunc("PUT /services/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var s Service
		if err := decode(r, &s); err != nil {
			fail(w, 400, err)
			return
		}
		if !validName(name) {
			fail(w, 400, errors.New("invalid service name"))
			return
		}
		if err := validateService(s); err != nil {
			fail(w, 400, err)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		old, exists := c.services[name]
		if exists && !sameLaunch(old.Launch, s.Launch) {
			fail(w, 409, errors.New("scale to zero and remove service before changing launch configuration"))
			return
		}
		c.services[name] = s
		if err := c.save(); err != nil {
			if exists {
				c.services[name] = old
			} else {
				delete(c.services, name)
			}
			fail(w, 500, err)
			return
		}
		c.lastScale[name] = time.Now()
		c.lowTicks[name] = 0
		c.event("service %s desired=%d", name, s.Replicas)
		Reply(w, 200, s)
	})
	admin.HandleFunc("POST /services/{name}/scale", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Replicas *int `json:"replicas"`
		}
		if err := decode(r, &v); err != nil || v.Replicas == nil {
			fail(w, 400, errors.New("replicas integer required"))
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		name := r.PathValue("name")
		s, ok := c.services[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		old := s
		s.Replicas = *v.Replicas
		if err := validateService(s); err != nil {
			fail(w, 400, err)
			return
		}
		c.services[name] = s
		if err := c.save(); err != nil {
			c.services[name] = old
			fail(w, 500, err)
			return
		}
		c.lastScale[name] = time.Now()
		c.lowTicks[name] = 0
		c.event("manual scale %s -> %d", name, s.Replicas)
		Reply(w, 200, map[string]int{"replicas": s.Replicas})
	})
	admin.HandleFunc("DELETE /services/{name}", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		name := r.PathValue("name")
		s, ok := c.services[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if s.Replicas != 0 {
			fail(w, 409, errors.New("scale to zero first"))
			return
		}
		delete(c.services, name)
		if err := c.save(); err != nil {
			c.services[name] = s
			fail(w, 500, err)
			return
		}
		Reply(w, 200, map[string]bool{"ok": true})
	})
	root := http.NewServeMux()
	root.HandleFunc("/proxy/{service}/{path...}", c.proxy)
	root.Handle("/", guard(c.token, admin))
	return root
}
func sameLaunch(a, b Launch) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
func (c *Controller) proxy(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	type target struct {
		url string
		rep Replica
	}
	targets := []target{}
	for _, n := range c.nodes {
		if n.Online {
			for _, rep := range n.Replicas {
				if rep.Service == r.PathValue("service") && rep.Healthy {
					targets = append(targets, target{n.URL, rep})
				}
			}
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].rep.ID < targets[j].rep.ID })
	if len(targets) == 0 {
		c.mu.Unlock()
		fail(w, 503, errors.New("no healthy replicas"))
		return
	}
	t := targets[c.next%uint64(len(targets))]
	c.next++
	c.mu.Unlock()
	u, _ := url.Parse(t.url)
	p := httputil.NewSingleHostReverseProxy(u)
	director := p.Director
	p.Director = func(req *http.Request) {
		director(req)
		req.URL.Path = "/invoke/" + t.rep.ID + "/" + r.PathValue("path")
		req.URL.RawPath = ""
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	p.Transport = proxyTransport
	p.ServeHTTP(w, r)
}
func (c *Controller) Reconcile(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var wg sync.WaitGroup
	previous := map[string]NodeState{}
	for _, n := range c.nodes {
		previous[n.ID] = *n
		wg.Add(1)
		go func(n *NodeState) {
			defer wg.Done()
			var reps []Replica
			err := rpc(ctx, c.client, "GET", n.URL+"/replicas", c.token, nil, &reps)
			was := n.Online
			n.Online = err == nil
			if err != nil {
				n.Error = err.Error()
				for i := range n.Replicas {
					n.Replicas[i].Healthy = false
				}
				if was {
					log.Printf("node %s offline", n.ID)
				}
				return
			}
			n.LastSeen = time.Now()
			n.Error = ""
			n.Replicas = reps
			if !was {
				log.Printf("node %s online", n.ID)
			}
		}(n)
	}
	wg.Wait()
	for id, n := range c.nodes {
		old := previous[id]
		if old.Online != n.Online {
			c.event("node %s online=%t", id, n.Online)
		}
		if n.Online && old.Online {
			for _, r := range old.Replicas {
				found := false
				for _, now := range n.Replicas {
					if r.ID == now.ID {
						found = true
						break
					}
				}
				if !found {
					c.event("replica %s disappeared from %s", r.ID, id)
				}
			}
		}
	}
	for _, n := range c.nodes {
		if !n.Online {
			continue
		}
		for _, rep := range append([]Replica(nil), n.Replicas...) {
			_, known := c.services[rep.Service]
			if !known || (!rep.Healthy && time.Since(rep.Started) > 5*time.Second) {
				c.remove(ctx, n, rep.ID)
			}
		}
	}
	names := make([]string, 0, len(c.services))
	for name := range c.services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := c.services[name]
		count, inflight := 0, 0
		for _, n := range c.nodes {
			if n.Online {
				for _, r := range n.Replicas {
					if r.Service == name {
						count++
						if r.Healthy {
							inflight += r.Inflight
						}
					}
				}
			}
		}
		if s.AutoScale.Enabled && count > 0 {
			a := s.AutoScale
			desired := s.Replicas
			if inflight > count*a.TargetInflight && time.Since(c.lastScale[name]) >= 3*time.Second {
				desired = max(s.Replicas, int(math.Ceil(float64(inflight)/float64(a.TargetInflight))))
				if desired > a.Max {
					desired = a.Max
				}
				c.lowTicks[name] = 0
			} else if inflight <= (count-1)*a.TargetInflight/2 {
				c.lowTicks[name]++
				if c.lowTicks[name] >= 8 && time.Since(c.lastScale[name]) >= 8*time.Second {
					desired = s.Replicas - 1
					if desired < a.Min {
						desired = a.Min
					}
				}
			} else {
				c.lowTicks[name] = 0
			}
			if desired != s.Replicas {
				old := s
				s.Replicas = desired
				c.services[name] = s
				if err := c.save(); err != nil {
					c.services[name] = old
					s = old
					log.Printf("autoscale persist: %v", err)
				} else {
					c.lastScale[name] = time.Now()
					c.lowTicks[name] = 0
					c.event("autoscale %s -> %d (inflight=%d)", name, desired, inflight)
				}
			}
		}
		for count < s.Replicas {
			n := c.least(name)
			if n == nil {
				break
			}
			if !c.create(ctx, n, name, s.Launch) {
				break
			}
			count++
		}
		for count > s.Replicas {
			n := c.most(name)
			if n == nil {
				break
			}
			rep := serviceRep(n, name)
			if !c.remove(ctx, n, rep.ID) {
				break
			}
			count--
		}
		// Move at most one replica per service per tick, start before stop.
		if count == s.Replicas && count > 0 {
			lo, hi := c.least(name), c.most(name)
			if lo != nil && hi != nil && serviceCount(hi, name)-serviceCount(lo, name) > 1 {
				old := serviceRep(hi, name)
				if c.create(ctx, lo, name, s.Launch) {
					c.remove(ctx, hi, old.ID)
				}
			}
		}
	}
}
func serviceCount(n *NodeState, name string) int {
	v := 0
	for _, r := range n.Replicas {
		if r.Service == name {
			v++
		}
	}
	return v
}
func serviceRep(n *NodeState, name string) Replica {
	for _, r := range n.Replicas {
		if r.Service == name {
			return r
		}
	}
	return Replica{}
}
func (c *Controller) least(name string) *NodeState {
	var best *NodeState
	for _, n := range c.nodes {
		if !n.Online {
			continue
		}
		if best == nil || serviceCount(n, name) < serviceCount(best, name) || (serviceCount(n, name) == serviceCount(best, name) && (len(n.Replicas) < len(best.Replicas) || (len(n.Replicas) == len(best.Replicas) && n.ID < best.ID))) {
			best = n
		}
	}
	return best
}
func (c *Controller) most(name string) *NodeState {
	var best *NodeState
	for _, n := range c.nodes {
		if !n.Online || serviceCount(n, name) == 0 {
			continue
		}
		if best == nil || serviceCount(n, name) > serviceCount(best, name) || (serviceCount(n, name) == serviceCount(best, name) && n.ID > best.ID) {
			best = n
		}
	}
	return best
}
func (c *Controller) create(ctx context.Context, n *NodeState, name string, launch Launch) bool {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return false
	}
	id := name + "-" + hex.EncodeToString(raw[:])
	if len(id) > 64 {
		id = hex.EncodeToString(raw[:])
	}
	var rep Replica
	err := rpc(ctx, c.client, "POST", n.URL+"/replicas", c.token, StartRequest{id, name, launch}, &rep)
	if err != nil {
		c.event("start %s on %s failed: %v", name, n.ID, err)
		return false
	}
	n.Replicas = append(n.Replicas, rep)
	c.event("started %s on %s", id, n.ID)
	return true
}
func (c *Controller) remove(ctx context.Context, n *NodeState, id string) bool {
	if err := rpc(ctx, c.client, "DELETE", n.URL+"/replicas/"+id, c.token, nil, nil); err != nil {
		c.event("stop %s failed: %v", id, err)
		return false
	}
	for i, r := range n.Replicas {
		if r.ID == id {
			n.Replicas = append(n.Replicas[:i], n.Replicas[i+1:]...)
			break
		}
	}
	c.event("removed %s on %s", id, n.ID)
	return true
}
func (c *Controller) Run(ctx context.Context, listen string) error {
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			c.Reconcile(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return serve(ctx, &http.Server{Handler: c.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}, l)
}

// TokenFromEnv keeps secrets out of process arguments.
func TokenFromEnv() (string, error) {
	t := strings.TrimSpace(os.Getenv("CLUSTER_TOKEN"))
	if len(t) < 24 || strings.Contains(t, "REPLACE_") {
		return "", errors.New("CLUSTER_TOKEN must contain at least 24 characters")
	}
	return t, nil
}

// Bootstrap applies controller-owned defaults only on the first start.
func (c *Controller) Bootstrap(path string) error {
	if path == "" {
		return nil
	}
	if _, err := os.Stat(c.file); err == nil {
		return nil
	} else if !os.IsNotExist(err) && c.file != "" {
		return err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var services map[string]Service
	if err = json.Unmarshal(b, &services); err != nil {
		return err
	}
	for name, s := range services {
		if !validName(name) {
			return errors.New("invalid bootstrap service name")
		}
		if err = validateService(s); err != nil {
			return err
		}
	}
	c.services = services
	return c.save()
}
