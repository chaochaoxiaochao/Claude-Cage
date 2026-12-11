package cage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"sync"
	"time"

	"github.com/miekg/dns"
)

const (
	GateClosed        = "closed"
	GateChecking      = "checking"
	GateRechecking    = "rechecking"
	GateOpen          = "open"
	GateLease         = 90 * time.Second
	DiagnosticHost    = "198.18.0.254"
	DiagnosticAddress = "198.18.0.254:80"
)

var ErrGateClosed = errors.New("Cage 外网未放行，请在工作台完成关键检查")

type GateCounters struct {
	TCPDenied     uint64 `json:"tcp_denied"`
	UDPDenied     uint64 `json:"udp_denied"`
	IPv6Denied    uint64 `json:"ipv6_denied"`
	PrivateDenied uint64 `json:"private_denied"`
	DNSDenied     uint64 `json:"dns_denied"`
	ProbeTCP      uint64 `json:"probe_tcp"`
	ProbeDNS      uint64 `json:"probe_dns"`
	FaultTCP      uint64 `json:"fault_tcp"`
	FaultDNS      uint64 `json:"fault_dns"`
}

type GateStatus struct {
	Epoch          uint64        `json:"epoch"`
	PolicyVerified bool          `json:"policy_verified"`
	Policy         string        `json:"policy"`
	RunID          string        `json:"run_id"`
	CheckID        string        `json:"check_id,omitempty"`
	CheckStartedAt time.Time     `json:"check_started_at,omitempty"`
	Configuration  string        `json:"configuration"`
	Mode           string        `json:"mode"`
	Fault          bool          `json:"fault"`
	Until          time.Time     `json:"until"`
	Reason         string        `json:"reason,omitempty"`
	Counters       GateCounters  `json:"counters"`
	Connections    int           `json:"connections"`
	Report         *SafetyReport `json:"report,omitempty"`
}

// EgressGate is owned by the hostagent, not by the guest or browser UI.
// Checking permits only the bounded synthetic diagnostic service. Rechecking
// keeps already-established public streams alive while denying new public TCP
// and DNS until a replacement report is accepted.
type EgressGate struct {
	config                            Config
	mu                                sync.Mutex
	raw, diagnostic, failedDiagnostic *Egress
	state                             GateStatus
	epoch                             uint64
	stateChanged                      chan struct{}
	publicEpoch                       uint64
	publicContext                     context.Context
	cancelPublic                      context.CancelFunc
	publicTimer                       *time.Timer
	publicUntil                       time.Time
	connections                       map[*gateConn]struct{}
	checkEpoch                        uint64
	checkContext                      context.Context
	cancelCheck                       context.CancelFunc
	checkTimer                        *time.Timer
	checkUntil                        time.Time
	checkConnections                  map[*gateConn]struct{}
	probeRequests                     int
}

func NewEgressGate(cfg Config) (*EgressGate, error) {
	raw, err := NewEgress(cfg)
	if err != nil {
		return nil, err
	}
	diagnostic, err := NewEgress(cfg)
	if err != nil {
		return nil, err
	}
	failed, err := NewEgress(cfg)
	if err != nil {
		return nil, err
	}
	failed.connect = unavailableProxy{}
	diagnostic.client.Transport.(*http.Transport).DisableKeepAlives = true
	failed.client.Transport.(*http.Transport).DisableKeepAlives = true
	publicContext, cancelPublic := context.WithCancel(context.Background())
	checkContext, cancelCheck := context.WithCancel(context.Background())
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		cancelPublic()
		cancelCheck()
		return nil, err
	}
	g := &EgressGate{
		config:           cfg,
		raw:              raw,
		diagnostic:       diagnostic,
		failedDiagnostic: failed,
		stateChanged:     make(chan struct{}),
		publicContext:    publicContext,
		cancelPublic:     cancelPublic,
		connections:      make(map[*gateConn]struct{}),
		checkContext:     checkContext,
		cancelCheck:      cancelCheck,
		checkConnections: make(map[*gateConn]struct{}),
		state: GateStatus{
			Policy:        SafetyPolicyVersion,
			RunID:         hex.EncodeToString(id[:]),
			Configuration: cfg.Fingerprint(),
			Mode:          GateClosed,
			Reason:        "等待关键检查",
		},
	}
	// DoH pools must obey revocation too; only this private transport can dial
	// the configured resolver hostname without accepting a guest-supplied host.
	raw.client.Transport.(*http.Transport).DialContext = g.dialDNS
	return g, nil
}

// SyncProxyRevision revokes every old connection/report while preserving the
// VM. A new proxy generation may carry its node's exit policy. Transports and
// guest settings stay identical. Completing a previously empty anchor is also
// allowed; both changes revoke authorization and require a fresh safety report.
func (g *EgressGate) SyncProxyRevision(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	g.mu.Lock()
	before, after := g.config, cfg
	oldPolicy, newPolicy := before.ExitPolicy.Normalized(), after.ExitPolicy.Normalized()
	initialBinding := oldPolicy.NeedsBinding() && !newPolicy.NeedsBinding() &&
		oldPolicy.Mode == newPolicy.Mode && oldPolicy.Scope == newPolicy.Scope &&
		(oldPolicy.IP == "" || oldPolicy.IP == newPolicy.IP) &&
		(oldPolicy.CountryCode == "" || oldPolicy.CountryCode == newPolicy.CountryCode) &&
		(oldPolicy.Region == "" || oldPolicy.Region == newPolicy.Region) &&
		(oldPolicy.City == "" || oldPolicy.City == newPolicy.City)
	if before.ProxyRevision != after.ProxyRevision || initialBinding {
		before.ExitPolicy, after.ExitPolicy = ExitPolicy{}, ExitPolicy{}
	}
	before.ProxyRevision, after.ProxyRevision = "", ""
	if !reflect.DeepEqual(before, after) || cfg.ProxyRevision == "" {
		g.mu.Unlock()
		return errors.New("出口地址或环境设置变化需要重启环境")
	}
	connections := g.closeLocked("代理节点已变更，等待重新检查")
	g.config = cfg
	g.state.Configuration = cfg.Fingerprint()
	g.state.Report = nil
	g.mu.Unlock()
	closeGateConnections(connections)
	return nil
}

func (g *EgressGate) Status() GateStatus {
	g.mu.Lock()
	var connections []*gateConn
	now := time.Now()
	if g.state.Mode == GateChecking && !now.Before(g.checkUntil) ||
		g.state.Mode == GateRechecking && (!now.Before(g.checkUntil) || !now.Before(g.publicUntil)) ||
		g.state.Mode == GateOpen && !now.Before(g.publicUntil) {
		connections = g.closeLocked("检查或监测授权已到期")
	}
	s := g.state
	s.Epoch = g.epoch
	s.PolicyVerified = g.raw.Allows("tcp", netip.MustParseAddrPort("1.1.1.1:443")) &&
		!g.raw.Allows("udp", netip.MustParseAddrPort("1.1.1.1:3478")) &&
		!g.raw.Allows("icmp", netip.MustParseAddrPort("1.1.1.1:1")) &&
		!g.raw.Allows("tcp", netip.MustParseAddrPort("[2606:4700:4700::1111]:443")) &&
		!g.raw.Allows("tcp", netip.MustParseAddrPort("127.0.0.1:17777"))
	s.Connections = len(g.connections)
	if s.Report != nil {
		r := *s.Report
		r.Checks = append([]SafetyCheck(nil), r.Checks...)
		s.Report = &r
	}
	g.mu.Unlock()
	closeGateConnections(connections)
	return s
}

func (g *EgressGate) publicValidLocked(epoch uint64) bool {
	now := time.Now()
	if g.publicEpoch != epoch || !now.Before(g.publicUntil) {
		return false
	}
	return g.state.Mode == GateOpen || g.state.Mode == GateRechecking && now.Before(g.checkUntil)
}

func (g *EgressGate) checkValidLocked(epoch uint64) bool {
	return g.checkEpoch == epoch && (g.state.Mode == GateChecking || g.state.Mode == GateRechecking) && time.Now().Before(g.checkUntil)
}

func (g *EgressGate) signalLocked() {
	close(g.stateChanged)
	g.stateChanged = make(chan struct{})
}

func (g *EgressGate) setStateLocked(mode string, fault bool, reason string) {
	g.epoch++
	g.state.Mode, g.state.Fault, g.state.Reason = mode, fault, reason
	g.signalLocked()
}

func (g *EgressGate) armLocked(duration time.Duration) {
	g.armUntilLocked(time.Now().Add(duration))
}

func (g *EgressGate) armUntilLocked(until time.Time) {
	if g.publicTimer != nil {
		g.publicTimer.Stop()
	}
	g.publicUntil = until
	g.state.Until = until
	epoch := g.publicEpoch
	g.publicTimer = time.AfterFunc(time.Until(until), func() {
		g.mu.Lock()
		if epoch != g.publicEpoch || time.Now().Before(g.publicUntil) {
			g.mu.Unlock()
			return
		}
		connections := g.closeLocked("检查或监测授权已到期")
		g.mu.Unlock()
		closeGateConnections(connections)
	})
}

func (g *EgressGate) armCheckUntilLocked(until time.Time) {
	if g.checkTimer != nil {
		g.checkTimer.Stop()
	}
	g.checkUntil = until
	if g.state.Mode == GateChecking {
		g.state.Until = until
	}
	epoch := g.checkEpoch
	g.checkTimer = time.AfterFunc(time.Until(until), func() {
		g.mu.Lock()
		if epoch != g.checkEpoch || time.Now().Before(g.checkUntil) {
			g.mu.Unlock()
			return
		}
		connections := g.closeLocked("检查或监测授权已到期")
		g.mu.Unlock()
		closeGateConnections(connections)
	})
}

// Caller holds mu; connection closure happens after unlocking. Public and
// diagnostic epochs are invalidated before a connection can finish registering.
func (g *EgressGate) revokePublicLocked() []*gateConn {
	g.cancelPublic()
	if g.publicTimer != nil {
		g.publicTimer.Stop()
	}
	g.publicEpoch++
	g.publicContext, g.cancelPublic = context.WithCancel(context.Background())
	g.publicUntil = time.Time{}
	connections := make([]*gateConn, 0, len(g.connections))
	for c := range g.connections {
		connections = append(connections, c)
	}
	g.connections = make(map[*gateConn]struct{})
	return connections
}

func (g *EgressGate) revokeCheckLocked() []*gateConn {
	g.cancelCheck()
	if g.checkTimer != nil {
		g.checkTimer.Stop()
	}
	g.checkEpoch++
	g.checkContext, g.cancelCheck = context.WithCancel(context.Background())
	g.checkUntil = time.Time{}
	connections := make([]*gateConn, 0, len(g.checkConnections))
	for c := range g.checkConnections {
		connections = append(connections, c)
	}
	g.checkConnections = make(map[*gateConn]struct{})
	return connections
}

func (g *EgressGate) closeLocked(reason string) []*gateConn {
	connections := append(g.revokePublicLocked(), g.revokeCheckLocked()...)
	g.setStateLocked(GateClosed, false, reason)
	g.state.CheckID = ""
	g.state.CheckStartedAt = time.Time{}
	g.state.Until = time.Time{}
	return connections
}

func closeGateConnections(connections []*gateConn) {
	for _, c := range connections {
		_ = c.Close()
	}
}

func (g *EgressGate) Close(reason string) {
	g.mu.Lock()
	connections := g.closeLocked(reason)
	g.mu.Unlock()
	closeGateConnections(connections)
}

func (g *EgressGate) BeginCheck() error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	g.mu.Lock()
	connections := append(g.revokePublicLocked(), g.revokeCheckLocked()...)
	g.setStateLocked(GateChecking, false, "关键检查进行中")
	g.state.CheckID = hex.EncodeToString(id[:])
	g.state.CheckStartedAt = time.Now()
	g.probeRequests = 0
	g.armCheckUntilLocked(time.Now().Add(3 * time.Minute))
	g.mu.Unlock()
	closeGateConnections(connections)
	return nil
}

func (g *EgressGate) BeginRecheck() error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	g.mu.Lock()
	if g.state.Mode != GateOpen || !g.publicValidLocked(g.publicEpoch) || g.state.Report == nil ||
		g.state.Report.Authorizes(g.state.RunID, g.state.Configuration, time.Now()) != nil {
		g.mu.Unlock()
		return ErrGateClosed
	}
	connections := g.revokeCheckLocked()
	g.setStateLocked(GateRechecking, false, "关键检查进行中")
	g.state.CheckID = hex.EncodeToString(id[:])
	g.state.CheckStartedAt = time.Now()
	g.state.Until = g.publicUntil
	g.probeRequests = 0
	g.armCheckUntilLocked(time.Now().Add(3 * time.Minute))
	g.mu.Unlock()
	closeGateConnections(connections)
	return nil
}

func (g *EgressGate) SetFault(fault bool) error {
	g.mu.Lock()
	mode := g.state.Mode
	if mode != GateChecking && mode != GateRechecking {
		g.mu.Unlock()
		return ErrGateClosed
	}
	if !g.checkValidLocked(g.checkEpoch) || mode == GateRechecking && !g.publicValidLocked(g.publicEpoch) {
		connections := g.closeLocked("检查或监测授权已到期")
		g.mu.Unlock()
		closeGateConnections(connections)
		return ErrGateClosed
	}
	until := g.checkUntil
	connections := g.revokeCheckLocked()
	g.setStateLocked(mode, fault, "关键检查进行中")
	if mode == GateRechecking {
		g.state.Until = g.publicUntil
	}
	g.armCheckUntilLocked(until)
	g.mu.Unlock()
	closeGateConnections(connections)
	return nil
}

func (g *EgressGate) Grant(report SafetyReport) error {
	g.mu.Lock()
	mode := g.state.Mode
	if mode != GateChecking && mode != GateRechecking {
		g.mu.Unlock()
		return errors.New("检测会话已失效，请重新检测")
	}
	if !g.checkValidLocked(g.checkEpoch) || mode == GateRechecking && !g.publicValidLocked(g.publicEpoch) {
		connections := g.closeLocked("检查或监测授权已到期")
		g.mu.Unlock()
		closeGateConnections(connections)
		return ErrGateClosed
	}
	if report.CheckID != g.state.CheckID || report.CreatedAt.Before(g.state.CheckStartedAt) {
		g.mu.Unlock()
		return errors.New("检测会话已失效，请重新检测")
	}
	if err := report.Authorizes(g.state.RunID, g.state.Configuration, time.Now()); err != nil {
		connections := g.closeLocked(err.Error())
		g.mu.Unlock()
		closeGateConnections(connections)
		return err
	}
	connections := g.revokeCheckLocked()
	g.setStateLocked(GateOpen, false, "")
	g.state.CheckID = ""
	g.state.CheckStartedAt = time.Time{}
	report.Checks = append([]SafetyCheck(nil), report.Checks...)
	g.state.Report = &report
	g.armReportLeaseLocked(report)
	g.mu.Unlock()
	closeGateConnections(connections)
	return nil
}

func (g *EgressGate) Renew(reportID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state.Mode != GateOpen || !g.publicValidLocked(g.publicEpoch) || g.state.Report == nil || g.state.Report.ID != reportID {
		return ErrGateClosed
	}
	if err := g.state.Report.Authorizes(g.state.RunID, g.state.Configuration, time.Now()); err != nil {
		return err
	}
	until := reportLeaseUntil(*g.state.Report, time.Now())
	if !until.Equal(g.publicUntil) {
		g.armUntilLocked(until)
	}
	return nil
}

func (g *EgressGate) armReportLeaseLocked(report SafetyReport) {
	g.armUntilLocked(reportLeaseUntil(report, time.Now()))
}

func reportLeaseUntil(report SafetyReport, now time.Time) time.Time {
	until := now.Add(GateLease)
	if expiry := report.CreatedAt.Add(SafetyReportLifetime); expiry.Before(until) {
		until = expiry
	}
	return until
}

func (g *EgressGate) Allows(network string, dst netip.AddrPort) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.checkValidLocked(g.checkEpoch) && network == "tcp" && dst.String() == DiagnosticAddress {
		return true
	}
	public := g.raw.Allows(network, dst)
	if g.state.Mode == GateOpen && g.publicValidLocked(g.publicEpoch) && public {
		return true
	}
	switch network {
	case "tcp":
		g.state.Counters.TCPDenied++
	case "udp":
		g.state.Counters.UDPDenied++
	}
	if dst.Addr().Is6() {
		g.state.Counters.IPv6Denied++
	}
	if !g.raw.public.Allows("tcp", dst) {
		g.state.Counters.PrivateDenied++
	}
	return false
}

func (g *EgressGate) operation(ctx context.Context, diagnostic bool) (context.Context, func(), uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var parent context.Context
	var epoch uint64
	if diagnostic {
		if !g.checkValidLocked(g.checkEpoch) {
			return nil, nil, 0, ErrGateClosed
		}
		parent, epoch = g.checkContext, g.checkEpoch
	} else {
		if g.state.Mode != GateOpen || !g.publicValidLocked(g.publicEpoch) {
			return nil, nil, 0, ErrGateClosed
		}
		parent, epoch = g.publicContext, g.publicEpoch
	}
	child, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(parent, cancel)
	return child, func() { stop(); cancel() }, epoch, nil
}

func (g *EgressGate) accountOperation(ctx context.Context) (context.Context, func(), uint64, bool, error) {
	waited := false
	for {
		g.mu.Lock()
		if g.state.Mode == GateOpen && g.publicValidLocked(g.publicEpoch) {
			child, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(g.publicContext, cancel)
			epoch := g.publicEpoch
			g.mu.Unlock()
			return child, func() { stop(); cancel() }, epoch, waited, nil
		}
		if g.state.Mode != GateRechecking || !g.publicValidLocked(g.publicEpoch) {
			g.mu.Unlock()
			return nil, nil, 0, waited, ErrGateClosed
		}
		changed := g.stateChanged
		g.mu.Unlock()
		waited = true
		select {
		case <-ctx.Done():
			return nil, nil, 0, waited, ctx.Err()
		case <-changed:
		}
	}
}

func (g *EgressGate) track(c net.Conn, epoch uint64) (net.Conn, error) {
	g.mu.Lock()
	// Admission is linearized by operation. A dial admitted while open may
	// finish its bounded proxy handshake after a recheck starts.
	if !g.publicValidLocked(epoch) || len(g.connections) >= 1024 {
		g.mu.Unlock()
		_ = c.SetDeadline(time.Now())
		_ = c.Close()
		return nil, ErrGateClosed
	}
	wrapped := &gateConn{Conn: c, gate: g, epoch: epoch}
	g.connections[wrapped] = struct{}{}
	g.mu.Unlock()
	return wrapped, nil
}

func (g *EgressGate) trackDiagnostic(c net.Conn, epoch uint64) (net.Conn, error) {
	g.mu.Lock()
	if !g.checkValidLocked(epoch) || len(g.checkConnections) >= 64 {
		g.mu.Unlock()
		_ = c.SetDeadline(time.Now())
		_ = c.Close()
		return nil, ErrGateClosed
	}
	wrapped := &gateConn{Conn: c, gate: g, epoch: epoch, diagnostic: true}
	g.checkConnections[wrapped] = struct{}{}
	g.mu.Unlock()
	return wrapped, nil
}

func (g *EgressGate) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dst, err := netip.ParseAddrPort(addr)
	if err != nil || network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, ErrGateClosed
	}
	if addr == DiagnosticAddress {
		return g.dialDiagnostic(ctx)
	}
	if !g.raw.Allows("tcp", dst) {
		return nil, ErrGateClosed
	}
	connection, err := g.dialDNS(ctx, network, addr)
	if errors.Is(err, ErrGateClosed) {
		g.mu.Lock()
		g.state.Counters.TCPDenied++
		g.mu.Unlock()
	}
	return connection, err
}

// Shared guarded dial; the resolver is the only caller allowed to supply names.
func (g *EgressGate) dialDNS(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, done, epoch, err := g.operation(ctx, false)
	if err != nil {
		return nil, err
	}
	defer done()
	c, err := g.raw.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return g.track(c, epoch)
}

func (g *EgressGate) ExchangeDNS(ctx context.Context, query *dns.Msg) (*dns.Msg, error) {
	ctx, done, epoch, err := g.operation(ctx, false)
	if err != nil {
		g.mu.Lock()
		g.state.Counters.DNSDenied++
		g.mu.Unlock()
		return nil, err
	}
	defer done()
	r, err := g.raw.ExchangeDNS(ctx, query)
	g.mu.Lock()
	valid := g.publicValidLocked(epoch)
	g.mu.Unlock()
	if !valid {
		return nil, ErrGateClosed
	}
	return r, err
}

type gateConn struct {
	net.Conn
	gate       *EgressGate
	epoch      uint64
	diagnostic bool
	once       sync.Once
}

func (c *gateConn) valid() bool {
	c.gate.mu.Lock()
	defer c.gate.mu.Unlock()
	if c.diagnostic {
		return c.gate.checkValidLocked(c.epoch)
	}
	return c.gate.publicValidLocked(c.epoch)
}
func (c *gateConn) Read(b []byte) (int, error) {
	if !c.valid() {
		_ = c.Close()
		return 0, ErrGateClosed
	}
	return c.Conn.Read(b)
}
func (c *gateConn) Write(b []byte) (int, error) {
	if !c.valid() {
		_ = c.Close()
		return 0, ErrGateClosed
	}
	return c.Conn.Write(b)
}

func (c *gateConn) CloseWrite() error {
	return closeWrite(c.Conn)
}

func (c *gateConn) Close() error {
	var err error
	c.once.Do(func() {
		_ = c.Conn.SetDeadline(time.Now())
		err = c.Conn.Close()
		c.gate.mu.Lock()
		if c.diagnostic {
			delete(c.gate.checkConnections, c)
		} else {
			delete(c.gate.connections, c)
		}
		c.gate.mu.Unlock()
	})
	return err
}

type unavailableProxy struct{}

func (unavailableProxy) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("proxy outage drill")
}
