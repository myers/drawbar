package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The health mux is served on every interface (kubelet probes reach it from
// the node), so it must not carry pprof: job pods can reach it too (#1).
func TestHealthMux_NoPprof(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux := newHealthMux(ok, ok, ok)
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=2", "/debug/pprof/heap"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s on health mux = %d, want 404", path, rec.Code)
		}
	}
	for _, path := range []string{"/healthz", "/readyz", "/metrics/active-jobs"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s on health mux = %d, want 200", path, rec.Code)
		}
	}
}

func TestPprofMux_ServesProfiles(t *testing.T) {
	mux := newPprofMux()
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=1", "/debug/pprof/cmdline"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s on pprof mux = %d, want 200", path, rec.Code)
		}
	}
}

func TestPprofAddr_IsLoopback(t *testing.T) {
	host, _, err := net.SplitHostPort(pprofAddr)
	if err != nil {
		t.Fatalf("pprofAddr %q: %v", pprofAddr, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Fatalf("pprofAddr %q must bind a loopback IP literal", pprofAddr)
	}
}
