package cluster

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

type Launch struct {
	Executable string            `json:"executable"`
	Args       []string          `json:"args"`
	Env        map[string]string `json:"env,omitempty"`
}
type AutoScale struct {
	Enabled        bool `json:"enabled"`
	Min            int  `json:"min"`
	Max            int  `json:"max"`
	TargetInflight int  `json:"target_inflight"`
}
type Service struct {
	Replicas  int       `json:"replicas"`
	Launch    Launch    `json:"launch"`
	AutoScale AutoScale `json:"autoscale"`
}
type Replica struct {
	ID       string    `json:"id"`
	Service  string    `json:"service"`
	Port     int       `json:"port"`
	PID      int       `json:"pid"`
	Started  time.Time `json:"started_at"`
	Uptime   float64   `json:"uptime_seconds"`
	Healthy  bool      `json:"healthy"`
	Inflight int       `json:"inflight"`
}
type Node struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}
type Event struct {
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

func Reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, code int, err error) {
	Reply(w, code, map[string]string{"error": err.Error()})
}
func decode(r *http.Request, v any) error {
	d := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}
func authorized(r *http.Request, token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) == 1
}
func guard(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r, token) {
			fail(w, 401, errors.New("invalid bearer token"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
func validName(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_", c) {
			return false
		}
	}
	return true
}
