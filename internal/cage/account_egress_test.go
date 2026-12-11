package cage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sylvinus/agent-vm/internal/exitpolicy"
	"github.com/sylvinus/agent-vm/internal/managedproxy"
)

func TestAccountRouteRequiresBothGateAndNodeEvidence(t *testing.T) {
	g := fixtureGate(t)
	verified := 0
	accepted := true
	h := nodeHandler{parent: g, life: t.Context(), fingerprint: g.Status().Configuration, verify: func(context.Context) error {
		verified++
		if !accepted {
			return errors.New("exit changed")
		}
		return nil
	}}
	reject := func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/dns", nil))
		if w.Code != http.StatusForbidden {
			t.Fatalf("closed gate served request: %d", w.Code)
		}
	}
	reject()
	if verified != 0 {
		t.Fatal("closed gate sent probes")
	}
	fixtureGrant(t, g)
	permit, err := h.check(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	accepted = false
	h.checked = time.Now().Add(-time.Minute)
	reject()
	select {
	case <-permit.Done():
	default:
		t.Fatal("active connections retained node permission")
	}
	g.Close("offline")
	accepted = true
	h.checked = time.Time{}
	reject()
	if verified != 2 {
		t.Fatal("unexpected verification count", verified)
	}
}

func TestLocationLookupOptionsFollowWorkbenchPreference(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	if LocationLookupOptions(configPath).IPInfoFallback {
		t.Fatal("missing preferences must keep the ipinfo.io fallback off")
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"reuse_claude_login":true}`, false},
		{`{"location_ipinfo_fallback":false}`, false},
		{`not json`, false},
		{`{"location_ipinfo_fallback":true}`, true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "workbench.json"), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := LocationLookupOptions(configPath).IPInfoFallback; got != tc.want {
			t.Fatalf("%s: IPInfoFallback = %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestSaveAndLoadNodeLocation(t *testing.T) {
	profile := t.TempDir()
	nodeID := strings.Repeat("a", 24)
	if _, ok := LoadNodeLocation(profile, nodeID); ok {
		t.Fatal("missing node location reported ok")
	}
	if _, ok := LoadNodeLocation(profile, "not-a-valid-node-id"); ok {
		t.Fatal("invalid node id reported ok")
	}
	policyFile := filepath.Join(managedproxy.Dir(profile), "account-policy", nodeID+".json")
	saveNodeLocation(policyFile, exitpolicy.Location{CountryCode: "jp", Timezone: "Asia/Tokyo"})
	got, ok := LoadNodeLocation(profile, nodeID)
	if !ok || got.CountryCode != "JP" || got.Timezone != "Asia/Tokyo" {
		t.Fatalf("LoadNodeLocation = (%+v, %v), want ({JP Asia/Tokyo}, true)", got, ok)
	}
}

func fixtureAccountRoute(t *testing.T) (*EgressGate, *httptest.Server, *atomic.Int32) {
	t.Helper()
	connections := new(atomic.Int32)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		connections.Add(1)
		conn, reader, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = reader.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = reader.Flush()
		_, _ = io.Copy(conn, reader)
	}))
	t.Cleanup(proxy.Close)
	cfg := DefaultConfig()
	cfg.ProxyURL = proxy.URL
	gate, err := NewEgressGate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gate.Close("test complete") })
	fixtureGrant(t, gate)
	raw, err := NewEgress(cfg)
	if err != nil {
		t.Fatal(err)
	}
	handler := &nodeHandler{
		parent:      gate,
		raw:         raw,
		life:        t.Context(),
		fingerprint: gate.Status().Configuration,
		verify:      func(context.Context) error { return nil },
	}
	broker := httptest.NewServer(handler)
	t.Cleanup(broker.Close)
	return gate, broker, connections
}

func dialAccountTunnel(broker *httptest.Server) (net.Conn, *bufio.Reader, *http.Response, error) {
	conn, err := net.Dial("tcp", broker.Listener.Addr().String())
	if err != nil {
		return nil, nil, nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprint(conn, "CONNECT 8.8.8.8:443 HTTP/1.1\r\nHost: 8.8.8.8:443\r\n\r\n"); err != nil {
		conn.Close()
		return nil, nil, nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, nil, nil, err
	}
	return conn, reader, response, nil
}

func assertAccountEcho(t *testing.T, conn net.Conn, reader *bufio.Reader, value string) {
	t.Helper()
	if _, err := io.WriteString(conn, value); err != nil {
		t.Fatal(err)
	}
	response := make([]byte, len(value))
	if _, err := io.ReadFull(reader, response); err != nil || string(response) != value {
		t.Fatalf("account tunnel echo = %q, %v; want %q", response, err, value)
	}
}

func TestAccountTunnelSurvivesRecheckFaultAndGrant(t *testing.T) {
	gate, broker, _ := fixtureAccountRoute(t)
	conn, reader, response, err := dialAccountTunnel(broker)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d", response.StatusCode)
	}
	assertAccountEcho(t, conn, reader, "open")
	if err := gate.BeginRecheck(); err != nil {
		t.Fatal(err)
	}
	assertAccountEcho(t, conn, reader, "rechecking")
	for _, fault := range []bool{true, false} {
		if err := gate.SetFault(fault); err != nil {
			t.Fatal(err)
		}
		assertAccountEcho(t, conn, reader, "fault")
	}
	report := fixtureSafetyReport(gate)
	report.ID = "account-recheck"
	if err := gate.Grant(report); err != nil {
		t.Fatal(err)
	}
	assertAccountEcho(t, conn, reader, "grant")
}

func TestAccountRequestWaitsForRecheckTransition(t *testing.T) {
	gate, broker, upstream := fixtureAccountRoute(t)
	if err := gate.BeginRecheck(); err != nil {
		t.Fatal(err)
	}
	type result struct {
		conn     net.Conn
		reader   *bufio.Reader
		response *http.Response
		err      error
	}
	request := func() <-chan result {
		finished := make(chan result, 1)
		go func() {
			conn, reader, response, err := dialAccountTunnel(broker)
			finished <- result{conn: conn, reader: reader, response: response, err: err}
		}()
		return finished
	}
	before := upstream.Load()
	finished := request()
	select {
	case <-finished:
		t.Fatal("account request did not wait during recheck")
	case <-time.After(50 * time.Millisecond):
	}
	if upstream.Load() != before {
		t.Fatal("waiting account request dialed upstream")
	}
	report := fixtureSafetyReport(gate)
	report.ID = "wait-success"
	if err := gate.Grant(report); err != nil {
		t.Fatal(err)
	}
	var opened result
	select {
	case opened = <-finished:
	case <-time.After(time.Second):
		t.Fatal("account request did not continue after grant")
	}
	if opened.err != nil {
		t.Fatal(opened.err)
	}
	if opened.response.StatusCode != http.StatusOK || upstream.Load() != before+1 {
		t.Fatalf("continued request status=%d upstream=%d", opened.response.StatusCode, upstream.Load())
	}
	assertAccountEcho(t, opened.conn, opened.reader, "continued")
	opened.conn.Close()

	if err := gate.BeginRecheck(); err != nil {
		t.Fatal(err)
	}
	before = upstream.Load()
	finished = request()
	select {
	case <-finished:
		t.Fatal("second account request did not wait during recheck")
	case <-time.After(50 * time.Millisecond):
	}
	gate.Close("failed recheck")
	var closed result
	select {
	case closed = <-finished:
	case <-time.After(time.Second):
		t.Fatal("account request did not fail after close")
	}
	if closed.err != nil {
		t.Fatal(closed.err)
	}
	defer closed.conn.Close()
	if closed.response.StatusCode != http.StatusServiceUnavailable || upstream.Load() != before {
		t.Fatalf("closed request status=%d upstream=%d want=%d", closed.response.StatusCode, upstream.Load(), before)
	}
}
