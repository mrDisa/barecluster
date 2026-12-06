package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "test-token-with-at-least-24-chars"

type fakeAgent struct {
	mu     sync.Mutex
	reps   map[string]Replica
	load   int
	server *httptest.Server
}

func fake(t *testing.T) *fakeAgent {
	t.Helper()
	a := &fakeAgent{reps: map[string]Replica{}}
	m := http.NewServeMux()
	m.HandleFunc("GET /replicas", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		out := []Replica{}
		for _, v := range a.reps {
			v.Inflight = a.load
			out = append(out, v)
		}
		Reply(w, 200, out)
	})
	m.HandleFunc("POST /replicas", func(w http.ResponseWriter, r *http.Request) {
		var v StartRequest
		_ = json.NewDecoder(r.Body).Decode(&v)
		a.mu.Lock()
		defer a.mu.Unlock()
		rep := Replica{ID: v.ID, Service: v.Service, Healthy: true, Started: time.Now()}
		a.reps[v.ID] = rep
		Reply(w, 201, rep)
	})
	m.HandleFunc("DELETE /replicas/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.reps, r.PathValue("id"))
		Reply(w, 200, true)
	})
	a.server = httptest.NewServer(guard(testToken, m))
	t.Cleanup(a.server.Close)
	return a
}
func setup(t *testing.T) (*Controller, *fakeAgent, *fakeAgent) {
	t.Helper()
	a, b := fake(t), fake(t)
	c, err := NewController(testToken, filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	c.nodes["a"] = &NodeState{Node: Node{"a", a.server.URL}}
	c.nodes["b"] = &NodeState{Node: Node{"b", b.server.URL}}
	c.services["demo"] = Service{Replicas: 3, Launch: Launch{Executable: "/app"}}
	return c, a, b
}
func count(c *Controller) int {
	n := 0
	for _, node := range c.nodes {
		if node.Online {
			n += len(node.Replicas)
		}
	}
	return n
}
func TestReconcileRecoveryAndBalancing(t *testing.T) {
	c, a, b := setup(t)
	ctx := context.Background()
	c.Reconcile(ctx)
	if count(c) != 3 || serviceCount(c.nodes["a"], "demo") != 2 {
		t.Fatal("initial placement")
	}
	a.mu.Lock()
	for id := range a.reps {
		delete(a.reps, id)
		break
	}
	a.mu.Unlock()
	c.Reconcile(ctx)
	if count(c) != 3 {
		t.Fatal("process not replaced")
	}
	a.server.Close()
	c.Reconcile(ctx)
	if c.nodes["a"].Online || count(c) != 3 {
		t.Fatal("node failure not recovered")
	}
	d := fake(t)
	c.nodes["c"] = &NodeState{Node: Node{"c", d.server.URL}}
	s := c.services["demo"]
	s.Replicas = 4
	c.services["demo"] = s
	c.Reconcile(ctx)
	if count(c) != 4 || serviceCount(c.nodes["c"], "demo") != 2 {
		t.Fatal("new node not balanced")
	}
	s.Replicas = 1
	c.services["demo"] = s
	c.Reconcile(ctx)
	if count(c) != 1 {
		t.Fatal("scale down")
	}
	_ = b
}
func TestAuthValidationAndPersistence(t *testing.T) {
	c, _, _ := setup(t)
	h := c.Handler()
	for _, path := range []string{"/status", "/nodes", "/services/demo/scale"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 401 {
			t.Fatal("unauthenticated admin", path, w.Code)
		}
	}
	request := func(body string) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/services/demo/scale", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+testToken)
		h.ServeHTTP(w, r)
		return w.Code
	}
	if request(`{"replicas":-1}`) != 400 || request(`{}`) != 400 || request(`{"replicas":2} {}`) != 400 {
		t.Fatal("invalid scale accepted")
	}
	if request(`{"replicas":5}`) != 200 {
		t.Fatal("valid scale rejected")
	}
	restored, err := NewController(testToken, c.file)
	if err != nil || restored.services["demo"].Replicas != 5 || len(restored.nodes) != 2 {
		t.Fatal("state not restored", err)
	}
	c.file = "/dev/null/state.json"
	if request(`{"replicas":2}`) != 500 || c.services["demo"].Replicas != 5 {
		t.Fatal("failed persistence did not roll back")
	}
}
func TestAutoscaleBoundsAndCooldown(t *testing.T) {
	c, a, b := setup(t)
	s := c.services["demo"]
	s.Replicas = 2
	s.AutoScale = AutoScale{Enabled: true, Min: 1, Max: 4, TargetInflight: 1}
	c.services["demo"] = s
	c.Reconcile(context.Background())
	a.mu.Lock()
	a.load = 3
	a.mu.Unlock()
	b.mu.Lock()
	b.load = 3
	b.mu.Unlock()
	c.Reconcile(context.Background())
	if c.services["demo"].Replicas != 4 {
		t.Fatal("load did not scale up to max")
	}
	a.mu.Lock()
	a.load = 0
	a.mu.Unlock()
	b.mu.Lock()
	b.load = 0
	b.mu.Unlock()
	for i := 0; i < 10; i++ {
		c.Reconcile(context.Background())
	}
	if c.services["demo"].Replicas != 4 {
		t.Fatal("cooldown ignored")
	}
	for target := 3; target >= 1; target-- {
		c.lastScale["demo"] = time.Now().Add(-time.Minute)
		for i := 0; i < 8; i++ {
			c.Reconcile(context.Background())
		}
		if c.services["demo"].Replicas != target {
			t.Fatal("scale down", target, c.services["demo"].Replicas)
		}
	}
}
func TestAgentRejectsUnknownExecutable(t *testing.T) {
	a := NewAgent(AgentConfig{Executable: "/bin/echo"})
	if _, err := a.start(StartRequest{ID: "rep", Service: "demo", Launch: Launch{Executable: "/bin/sh"}}); err == nil {
		t.Fatal("unapproved executable accepted")
	}
}
