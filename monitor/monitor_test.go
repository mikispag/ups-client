package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mikispag/ups-client/nut"
)

// fakeConn is a scriptable Conn. statusSeq is consumed one entry per
// GetVar(ups, "ups.status") call; once exhausted, the last entry repeats.
// listVars is returned for every ListVars call. If failGet is non-nil, it is
// returned instead of the next status.
type fakeConn struct {
	mu         sync.Mutex
	statusSeq  []string
	idx        int
	listVars   map[string]string
	failGet    error
	failList   error
	failAlarm  error
	omitStatus bool
	closed     bool
}

func (f *fakeConn) GetVar(ups, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGet != nil {
		err := f.failGet
		return "", err
	}
	if name != "ups.status" {
		return f.listVars[name], f.failAlarm
	}
	if len(f.statusSeq) == 0 {
		return "OL", nil
	}
	if f.idx >= len(f.statusSeq) {
		return f.statusSeq[len(f.statusSeq)-1], nil
	}
	s := f.statusSeq[f.idx]
	f.idx++
	return s, nil
}

func (f *fakeConn) ListVars(ups string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList != nil {
		return nil, f.failList
	}
	out := map[string]string{"ups.status": "OL"}
	for k, v := range f.listVars {
		out[k] = v
	}
	if len(f.statusSeq) > 0 {
		out["ups.status"] = f.statusSeq[0]
	}
	if f.omitStatus {
		delete(out, "ups.status")
	}
	return out, nil
}

func (f *fakeConn) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// recordingSink stores every event for later inspection.
type recordingSink struct {
	mu     sync.Mutex
	events []Event
}

func (r *recordingSink) Dispatch(_ context.Context, e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}
func (r *recordingSink) Kinds() []EventKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]EventKind, 0, len(r.events))
	for _, e := range r.events {
		out = append(out, e.Kind)
	}
	return out
}

func newMonitorWithStatus(t *testing.T, statuses ...string) (*Monitor, *recordingSink, *fakeConn) {
	t.Helper()
	fc := &fakeConn{statusSeq: statuses, listVars: map[string]string{"battery.charge": "100"}}
	rs := &recordingSink{}
	cfg := Config{
		UPS:              "ups",
		StatusInterval:   10 * time.Millisecond,
		SnapshotInterval: time.Hour, // disable in tests
		ReconnectBackoff: 5 * time.Millisecond,
	}
	m := New(cfg, func(ctx context.Context) (Conn, error) { return fc, nil }, rs, nil)
	return m, rs, fc
}

// runFor steps the monitor through one connect + n status polls and returns.
func runFor(t *testing.T, m *Monitor, polls int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	// Connect + len(statusSeq) ticks; give a generous wall-clock budget.
	timeout := time.After(time.Duration(polls+5) * 50 * time.Millisecond)
	deadline := time.NewTimer(time.Duration(polls+2) * m.cfg.StatusInterval)
	<-deadline.C
	cancel()
	select {
	case <-done:
	case <-timeout:
		t.Fatal("monitor did not stop in time")
	}
}

func TestMonitorEmitsStartup(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OL")
	runFor(t, m, 1)
	if len(rs.events) == 0 || rs.events[0].Kind != EventStartup {
		t.Fatalf("first event = %v", rs.Kinds())
	}
}

func TestMonitorOnBattLowBattOnline(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t,
		"OL",            // initial connect
		"OL",            // first poll: no change
		"OB DISCHRG",    // power loss
		"OB DISCHRG LB", // low battery
		"OL CHRG",       // power restored, charging
	)
	runFor(t, m, 5)

	kinds := rs.Kinds()
	want := []EventKind{EventStartup, EventOnBatt, EventLowBatt, EventOnline}
	if !containsInOrder(kinds, want) {
		t.Errorf("events = %v; want sequence containing %v", kinds, want)
	}
}

func TestMonitorBareLBOnOLIsSuppressed(t *testing.T) {
	// APC BX-series firmware spuriously asserts LB (and RB) during periodic
	// battery self-tests at full charge while on mains. The status string
	// looks like "OL LB RB". LOWBATT must NOT fire because there is no
	// shutdown coming — we are still online — and the alert would be
	// noise. ONBATT is also absent, so we know there's nothing real here.
	m, rs, _ := newMonitorWithStatus(t,
		"OL",
		"OL LB RB", // firmware glitch
		"OL",       // glitch clears
	)
	runFor(t, m, 3)
	for _, e := range rs.events {
		if e.Kind == EventLowBatt {
			t.Errorf("LOWBATT must not fire for bare LB on OL; events: %v", rs.Kinds())
		}
	}
}

func TestMonitorReplBattDebounce(t *testing.T) {
	// RB appears, then disappears within debounce window — must NOT emit.
	fc := &fakeConn{statusSeq: []string{"OL", "OL RB", "OL"}, listVars: map[string]string{}}
	rs := &recordingSink{}
	cfg := Config{
		UPS:              "ups",
		StatusInterval:   10 * time.Millisecond,
		SnapshotInterval: time.Hour,
		ReconnectBackoff: 5 * time.Millisecond,
		ReplBattDebounce: 500 * time.Millisecond,
	}
	m := New(cfg, func(ctx context.Context) (Conn, error) { return fc, nil }, rs, nil)
	runFor(t, m, 3)
	for _, e := range rs.events {
		if e.Kind == EventReplBatt {
			t.Errorf("REPLBATT should have been debounced; got %v", rs.Kinds())
		}
	}
}

func TestMonitorReplBattConfirmed(t *testing.T) {
	// RB persists past the debounce — should emit exactly once.
	fc := &fakeConn{statusSeq: []string{"OL RB"}, listVars: map[string]string{}}
	rs := &recordingSink{}
	cfg := Config{
		UPS:              "ups",
		StatusInterval:   10 * time.Millisecond,
		SnapshotInterval: time.Hour,
		ReconnectBackoff: 5 * time.Millisecond,
		ReplBattDebounce: 20 * time.Millisecond,
	}
	m := New(cfg, func(ctx context.Context) (Conn, error) { return fc, nil }, rs, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = m.Run(ctx)
	count := 0
	for _, e := range rs.events {
		if e.Kind == EventReplBatt {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 REPLBATT, got %d (%v)", count, rs.Kinds())
	}
}

func TestMonitorAlarmDebounce(t *testing.T) {
	// ALARM rises then clears within the debounce window — APC BX self-test
	// pattern. Neither ALARM nor NOTALARM must fire (NOTALARM without a
	// matching ALARM would be a confusing notification).
	fc := &fakeConn{statusSeq: []string{"OL", "OL ALARM", "OL"}, listVars: map[string]string{}}
	rs := &recordingSink{}
	cfg := Config{
		UPS:              "ups",
		StatusInterval:   10 * time.Millisecond,
		SnapshotInterval: time.Hour,
		ReconnectBackoff: 5 * time.Millisecond,
		AlarmDebounce:    500 * time.Millisecond,
	}
	m := New(cfg, func(ctx context.Context) (Conn, error) { return fc, nil }, rs, nil)
	runFor(t, m, 3)
	for _, e := range rs.events {
		if e.Kind == EventAlarm || e.Kind == EventNotAlarm {
			t.Errorf("ALARM/NOTALARM should have been debounced; got %v", rs.Kinds())
		}
	}
}

func TestMonitorAlarmConfirmedSurfacesReason(t *testing.T) {
	// ALARM persists past the debounce — should emit exactly once, and the
	// snapshot must carry ups.alarm so notifier templates can render the
	// actual reason instead of a bare "alarm" string.
	fc := &fakeConn{
		statusSeq: []string{"OL ALARM"},
		listVars:  map[string]string{"ups.alarm": "Replace battery"},
	}
	rs := &recordingSink{}
	cfg := Config{
		UPS:              "ups",
		StatusInterval:   10 * time.Millisecond,
		SnapshotInterval: time.Hour,
		ReconnectBackoff: 5 * time.Millisecond,
		AlarmDebounce:    20 * time.Millisecond,
	}
	m := New(cfg, func(ctx context.Context) (Conn, error) { return fc, nil }, rs, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = m.Run(ctx)
	count := 0
	var alarmEvent Event
	for _, e := range rs.events {
		if e.Kind == EventAlarm {
			count++
			alarmEvent = e
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 ALARM, got %d (%v)", count, rs.Kinds())
	}
	if got := alarmEvent.Snapshot.Vars["ups.alarm"]; got != "Replace battery" {
		t.Errorf("ALARM snapshot missing ups.alarm reason: got %q", got)
	}
}

func TestMonitorBypassEnterLeave(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OL", "OL BYPASS", "OL")
	runFor(t, m, 3)
	kinds := rs.Kinds()
	if !containsInOrder(kinds, []EventKind{EventBypass, EventNotBypass}) {
		t.Errorf("expected BYPASS then NOTBYPASS in %v", kinds)
	}
}

func TestMonitorOverloadEdges(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OL", "OL OVER", "OL")
	runFor(t, m, 3)
	if !containsInOrder(rs.Kinds(), []EventKind{EventOverload, EventNotOverload}) {
		t.Errorf("missing overload edges: %v", rs.Kinds())
	}
}

func TestMonitorFSDFires(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OL", "OB DISCHRG LB FSD")
	runFor(t, m, 2)
	saw := false
	for _, e := range rs.events {
		if e.Kind == EventFSD {
			saw = true
		}
	}
	if !saw {
		t.Errorf("FSD not emitted: %v", rs.Kinds())
	}
}

func TestMonitorCommBadAndOK(t *testing.T) {
	calls := 0
	dialErr := errors.New("dial fail")
	fc := &fakeConn{statusSeq: []string{"OL"}}
	rs := &recordingSink{}
	cfg := Config{
		UPS:              "ups",
		StatusInterval:   10 * time.Millisecond,
		SnapshotInterval: time.Hour,
		ReconnectBackoff: 5 * time.Millisecond,
		NoCommThreshold:  0, // disable NOCOMM escalation in this test
	}
	dialer := func(ctx context.Context) (Conn, error) {
		calls++
		if calls == 1 {
			return nil, dialErr
		}
		return fc, nil
	}
	m := New(cfg, dialer, rs, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_ = m.Run(ctx)
	saw := map[EventKind]bool{}
	for _, e := range rs.events {
		saw[e.Kind] = true
	}
	if !saw[EventCommBad] {
		t.Errorf("expected COMMBAD: %v", rs.Kinds())
	}
	// On reconnect we emit COMMOK then STARTUP-like resync.
	if !saw[EventCommOK] {
		t.Errorf("expected COMMOK after reconnect: %v", rs.Kinds())
	}
}

func TestMonitorNoCommEscalation(t *testing.T) {
	dialErr := errors.New("dial fail")
	rs := &recordingSink{}
	cfg := Config{
		UPS:              "ups",
		StatusInterval:   10 * time.Millisecond,
		SnapshotInterval: time.Hour,
		ReconnectBackoff: 5 * time.Millisecond,
		NoCommThreshold:  30 * time.Millisecond,
	}
	m := New(cfg, func(ctx context.Context) (Conn, error) { return nil, dialErr }, rs, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = m.Run(ctx)
	count := 0
	for _, e := range rs.events {
		if e.Kind == EventNoComm {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 NOCOMM, got %d (%v)", count, rs.Kinds())
	}
}

func TestStaleDataIsTransient(t *testing.T) {
	if !nut.IsTransient(&nut.ProtocolError{Code: "DATA-STALE"}) {
		t.Error("DATA-STALE should be transient (sanity check from monitor pkg)")
	}
}

func TestAllEventKinds(t *testing.T) {
	if len(AllEventKinds()) < 20 {
		t.Errorf("AllEventKinds returned only %d", len(AllEventKinds()))
	}
}

func TestSinkFunc(t *testing.T) {
	called := false
	var s Sink = SinkFunc(func(_ context.Context, _ Event) { called = true })
	s.Dispatch(context.Background(), Event{Kind: EventOnline})
	if !called {
		t.Error("SinkFunc not invoked")
	}
}

func TestSnapshotGet(t *testing.T) {
	s := Snapshot{Vars: map[string]string{"ups.load": "42"}}
	if s.Get("ups.load") != "42" {
		t.Errorf("Get failed: %q", s.Get("ups.load"))
	}
	if s.Get("missing") != "" {
		t.Errorf("Get missing should be empty")
	}
}

func containsInOrder(haystack, needle []EventKind) bool {
	i := 0
	for _, h := range haystack {
		if i < len(needle) && h == needle[i] {
			i++
		}
	}
	return i == len(needle)
}

func TestMonitorInitialFaults(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OB LB FSD BYPASS OVER OFF RB ALARM")
	if err := m.tryConnect(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []EventKind{EventStartup, EventOnBatt, EventLowBatt, EventFSD, EventBypass, EventOverload, EventOff, EventReplBatt, EventAlarm} {
		if !slices.Contains(rs.Kinds(), kind) {
			t.Errorf("initial fault %s missing from %v", kind, rs.Kinds())
		}
	}
}

func TestMonitorBulkRefreshDetectsTransitions(t *testing.T) {
	m, rs, fc := newMonitorWithStatus(t, "OL")
	ctx := context.Background()
	if err := m.tryConnect(ctx); err != nil {
		t.Fatal(err)
	}
	fc.statusSeq = []string{"OB LB"}
	if err := m.refreshVars(ctx); err != nil {
		t.Fatal(err)
	}
	if !containsInOrder(rs.Kinds(), []EventKind{EventLowBatt, EventOnBatt}) {
		t.Errorf("bulk refresh lost fault: %v", rs.Kinds())
	}
	if m.last.Status != "OB LB" || !slices.Equal(m.last.Tokens, []string{"LB", "OB"}) {
		t.Errorf("inconsistent snapshot: %+v", m.last)
	}
	fc.statusSeq = []string{"OL"}
	if err := m.pollStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if !containsInOrder(rs.Kinds(), []EventKind{EventOnBatt, EventOnline}) {
		t.Errorf("lost recovery after bulk refresh: %v", rs.Kinds())
	}
	for _, e := range rs.events {
		if e.Kind == EventOnBatt && e.Previous.Status != "OL" {
			t.Errorf("incorrect previous status: %q", e.Previous.Status)
		}
	}
}

func TestMonitorConfirmedAlarmsAcrossReconnect(t *testing.T) {
	for _, after := range []string{"OL", "OL ALARM RB"} {
		t.Run(after, func(t *testing.T) {
			m, rs, fc := newMonitorWithStatus(t, "OL ALARM RB")
			ctx := context.Background()
			if err := m.tryConnect(ctx); err != nil {
				t.Fatal(err)
			}
			if err := m.pollStatus(ctx); err != nil {
				t.Fatal(err)
			}
			m.handleConnErr(ctx, "status", io.EOF)
			fc.statusSeq = []string{after}
			if err := m.tryConnect(ctx); err != nil {
				t.Fatal(err)
			}
			counts := make(map[EventKind]int)
			for _, e := range rs.events {
				counts[e.Kind]++
			}
			if counts[EventAlarm] != 1 || counts[EventReplBatt] != 1 {
				t.Errorf("reconnect repeated confirmed faults: %v", rs.Kinds())
			}
			if after == "OL" && counts[EventNotAlarm] != 1 {
				t.Errorf("lost alarm recovery during outage: %v", rs.Kinds())
			}
		})
	}
}

func TestMonitorProtocolFailureMarksCommBad(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OL")
	ctx := context.Background()
	m.handleConnErr(ctx, "status", &nut.ProtocolError{Code: "ACCESS-DENIED"})
	if !slices.Contains(rs.Kinds(), EventCommBad) {
		t.Fatalf("failure left monitor apparently healthy: %v", rs.Kinds())
	}
	if rs.events[0].Snapshot.UPS != "ups" {
		t.Errorf("communication event has no UPS: %+v", rs.events[0])
	}
}

func TestMonitorAlarmTransportFailure(t *testing.T) {
	m, _, fc := newMonitorWithStatus(t, "OL")
	if err := m.tryConnect(context.Background()); err != nil {
		t.Fatal(err)
	}
	fc.statusSeq = []string{"OL ALARM"}
	fc.failAlarm = io.EOF
	if err := m.pollStatus(context.Background()); !errors.Is(err, io.EOF) {
		t.Errorf("alarm transport error swallowed: %v", err)
	}
}

func TestMonitorNoCommDuringReconnectWait(t *testing.T) {
	rs := &recordingSink{}
	m := New(Config{UPS: "ups", ReconnectBackoff: time.Hour, NoCommThreshold: 10 * time.Millisecond},
		func(context.Context) (Conn, error) { return nil, io.EOF }, rs, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rs.Kinds(), EventNoComm) {
		t.Errorf("reconnect wait delayed NOCOMM: %v", rs.Kinds())
	}
}

func TestMonitorProbesBeforeNoComm(t *testing.T) {
	rs := &recordingSink{}
	fc := &fakeConn{statusSeq: []string{"OL"}, listVars: map[string]string{"battery.charge": "100"}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	sink := SinkFunc(func(ctx context.Context, e Event) {
		rs.Dispatch(ctx, e)
		if e.Kind == EventCommOK {
			cancel()
		}
	})

	var calls int
	m := New(Config{
		UPS:              "ups",
		StatusInterval:   50 * time.Millisecond,
		SnapshotInterval: time.Hour,
		ReconnectBackoff: time.Hour,
		NoCommThreshold:  20 * time.Millisecond,
	}, func(context.Context) (Conn, error) {
		calls++
		if calls == 1 {
			return nil, &nut.ProtocolError{Code: "DATA-STALE"}
		}
		return fc, nil
	}, sink, nil)

	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if calls < 2 {
		t.Fatalf("expected reconnect probe at NOCOMM deadline, got %d dial calls", calls)
	}
	if slices.Contains(rs.Kinds(), EventNoComm) {
		t.Errorf("emitted false NOCOMM despite healthy probe: %v", rs.Kinds())
	}
	if !slices.Contains(rs.Kinds(), EventCommOK) {
		t.Errorf("expected COMMOK after healthy probe: %v", rs.Kinds())
	}
}

func TestMonitorCancelledBeforeRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rs := &recordingSink{}
	calls := 0
	m := New(Config{UPS: "ups"}, func(context.Context) (Conn, error) {
		calls++
		return nil, ctx.Err()
	}, rs, nil)
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || len(rs.events) != 0 {
		t.Errorf("cancelled run connected/emitted events: calls=%d events=%v", calls, rs.Kinds())
	}
}

type blockingConn struct {
	*fakeConn
	entered chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (c *blockingConn) ListVars(string) (map[string]string, error) {
	close(c.entered)
	<-c.closed
	return nil, io.ErrClosedPipe
}

func (c *blockingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.fakeConn.Close()
}

func TestMonitorCancellationInterruptsRead(t *testing.T) {
	c := &blockingConn{fakeConn: &fakeConn{}, entered: make(chan struct{}), closed: make(chan struct{})}
	t.Cleanup(func() { _ = c.Close() })
	rs := &recordingSink{}
	m := New(Config{UPS: "ups"}, func(context.Context) (Conn, error) { return c, nil }, rs, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	select {
	case <-c.entered:
	case <-time.After(time.Second):
		t.Fatal("monitor did not begin initial read")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled monitor did not interrupt blocked read")
	}
	if len(rs.Kinds()) != 0 {
		t.Errorf("shutdown produced communication alerts: %v", rs.Kinds())
	}
}

func TestMonitorRejectsEmptyStatus(t *testing.T) {
	for _, operation := range []string{"connect", "status", "snapshot"} {
		t.Run(operation, func(t *testing.T) {
			m, rs, fc := newMonitorWithStatus(t, "OL ALARM")
			ctx := context.Background()
			if operation != "connect" {
				if err := m.tryConnect(ctx); err != nil {
					t.Fatal(err)
				}
			}
			fc.statusSeq = []string{" "}
			var err error
			switch operation {
			case "connect":
				err = m.tryConnect(ctx)
			case "status":
				err = m.pollStatus(ctx)
			case "snapshot":
				err = m.refreshVars(ctx)
			}
			if err == nil {
				t.Error("empty status accepted as healthy snapshot")
			}
			if slices.Contains(rs.Kinds(), EventNotAlarm) {
				t.Errorf("empty status cleared a real alarm: %v", rs.Kinds())
			}
		})
	}
}

func TestMonitorRejectsWaitStatus(t *testing.T) {
	for _, operation := range []string{"connect", "status", "snapshot"} {
		t.Run(operation, func(t *testing.T) {
			m, rs, fc := newMonitorWithStatus(t, "OL ALARM")
			ctx := context.Background()
			if operation != "connect" {
				if err := m.tryConnect(ctx); err != nil {
					t.Fatal(err)
				}
			}
			fc.statusSeq = []string{"WAIT"}
			var err error
			switch operation {
			case "connect":
				err = m.tryConnect(ctx)
			case "status":
				err = m.pollStatus(ctx)
			case "snapshot":
				err = m.refreshVars(ctx)
			}
			if err == nil {
				t.Error("WAIT status accepted as healthy snapshot")
			}
			if slices.Contains(rs.Kinds(), EventNotAlarm) {
				t.Errorf("WAIT status cleared a real alarm: %v", rs.Kinds())
			}
			if slices.Contains(rs.Kinds(), EventCommOK) {
				t.Errorf("WAIT status emitted COMMOK: %v", rs.Kinds())
			}
		})
	}
}

func TestMonitorWaitStatusDuringOutageDoesNotEmitCommOK(t *testing.T) {
	m, rs, fc := newMonitorWithStatus(t, "OL")
	ctx := context.Background()
	if err := m.tryConnect(ctx); err != nil {
		t.Fatal(err)
	}
	m.handleConnErr(ctx, "status", io.EOF)
	if !slices.Contains(rs.Kinds(), EventCommBad) {
		t.Fatalf("expected COMMBAD: %v", rs.Kinds())
	}
	fc.statusSeq = []string{"WAIT"}
	err := m.tryConnect(ctx)
	if err == nil {
		t.Fatal("tryConnect succeeded with WAIT status")
	}
	if slices.Contains(rs.Kinds(), EventCommOK) {
		t.Errorf("tryConnect with WAIT status emitted COMMOK: %v", rs.Kinds())
	}
	if !m.commBad {
		t.Error("tryConnect with WAIT cleared commBad state")
	}
}

func TestMonitorBulkRefreshMissingStatus(t *testing.T) {
	for _, failGet := range []error{nil, io.EOF} {
		t.Run(fmt.Sprint(failGet), func(t *testing.T) {
			m, rs, fc := newMonitorWithStatus(t, "OL ALARM RB")
			m.cfg.AlarmDebounce = time.Minute
			m.cfg.ReplBattDebounce = time.Minute
			ctx := context.Background()
			if err := m.tryConnect(ctx); err != nil {
				t.Fatal(err)
			}
			m.alarmFirstSeen = time.Now().Add(-2 * time.Minute)
			m.rbFirstSeen = m.alarmFirstSeen
			fc.omitStatus = true
			fc.statusSeq = []string{"OL"}
			fc.failGet = failGet
			if err := m.refreshVars(ctx); !errors.Is(err, failGet) {
				t.Errorf("refresh error = %v; want %v", err, failGet)
			}
			if failGet == nil && m.last.Status != "OL" {
				t.Errorf("refresh retained stale status: %q", m.last.Status)
			}
			if failGet != nil && m.last.Status != "OL ALARM RB" {
				t.Errorf("failed refresh replaced last good status: %q", m.last.Status)
			}
			for _, kind := range []EventKind{EventAlarm, EventReplBatt} {
				if slices.Contains(rs.Kinds(), kind) {
					t.Errorf("unobserved stale status confirmed %s", kind)
				}
			}
		})
	}
}

func TestMonitorCriticalEventsPrecedeOtherNotifications(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		want   []EventKind
	}{
		{"healthy startup", "OL", []EventKind{EventStartup, EventOnline}},
		{"critical startup", "OB LB FSD BYPASS", []EventKind{EventFSD, EventLowBatt, EventStartup, EventBypass, EventOnBatt}},
		{"low battery startup", "OB LB", []EventKind{EventLowBatt, EventStartup, EventOnBatt}},
		{"critical poll", "OB LB FSD BYPASS", []EventKind{EventFSD, EventLowBatt, EventBypass, EventOnBatt}},
		{"critical reconnect", "OB LB FSD BYPASS", []EventKind{EventFSD, EventLowBatt, EventCommOK, EventBypass, EventOnBatt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rs, fc := newMonitorWithStatus(t, "OL")
			ctx := context.Background()
			if tc.name == "critical poll" || tc.name == "critical reconnect" {
				if err := m.tryConnect(ctx); err != nil {
					t.Fatal(err)
				}
				if tc.name == "critical reconnect" {
					m.handleConnErr(ctx, "status", io.EOF)
				}
				rs.events = nil
			}
			fc.statusSeq = []string{tc.status}
			var err error
			if tc.name == "critical poll" {
				err = m.pollStatus(ctx)
			} else {
				err = m.tryConnect(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := rs.Kinds(); !slices.Equal(got, tc.want) {
				t.Errorf("events = %v; want %v", got, tc.want)
			}
		})
	}
}

type alarmProbeConn struct {
	*fakeConn
	alarm func() (string, error)
}

func (c *alarmProbeConn) GetVar(ups, name string) (string, error) {
	if name == "ups.alarm" {
		return c.alarm()
	}
	return c.fakeConn.GetVar(ups, name)
}

func TestMonitorCriticalStatusPrecedesOptionalAlarmRead(t *testing.T) {
	m, rs, fc := newMonitorWithStatus(t, "OL")
	ctx := context.Background()
	if err := m.tryConnect(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.closeConn()
	rs.events = nil
	fc.statusSeq = []string{"OB LB FSD ALARM"}
	c := &alarmProbeConn{fakeConn: fc, alarm: func() (string, error) {
		if !slices.Equal(rs.Kinds(), []EventKind{EventFSD, EventLowBatt}) {
			t.Errorf("optional alarm read preceded critical status events: %v", rs.Kinds())
		}
		return "", io.EOF
	}}
	m.conn = c
	if err := m.pollStatus(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("poll error = %v", err)
	}
	if m.last.Status != "OB LB FSD ALARM" {
		t.Errorf("alarm failure discarded observed status: %q", m.last.Status)
	}
	for _, kind := range []EventKind{EventFSD, EventLowBatt} {
		count := 0
		for _, event := range rs.events {
			if event.Kind == kind {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s emitted %d times", kind, count)
		}
	}
}

func TestMonitorDebounceUsesObservationTime(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OL")
	m.cfg.ReplBattDebounce = time.Minute
	m.cfg.AlarmDebounce = time.Minute
	observed := time.Now().Add(-time.Hour)
	status := nut.ParseStatus("OL RB ALARM")
	snap := Snapshot{UPS: "ups", Status: "OL RB ALARM", Tokens: status.Tokens(), Time: observed}
	m.diffAndEmit(context.Background(), snap, status)
	if m.rbFirstSeen != observed || m.alarmFirstSeen != observed {
		t.Errorf("debounce started at dispatch time: RB=%v ALARM=%v, observation=%v", m.rbFirstSeen, m.alarmFirstSeen, observed)
	}
	m.prev = status
	m.last = snap
	snap.Time = observed.Add(2 * time.Minute)
	m.diffAndEmit(context.Background(), snap, status)
	if !slices.Contains(rs.Kinds(), EventReplBatt) || !slices.Contains(rs.Kinds(), EventAlarm) {
		t.Errorf("observed sustained faults were not confirmed: %v", rs.Kinds())
	}
}

func TestMonitorOptionalAlarmDoesNotMutateDispatchedSnapshots(t *testing.T) {
	m, rs, fc := newMonitorWithStatus(t, "OL")
	ctx := context.Background()
	if err := m.tryConnect(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.closeConn()
	fc.statusSeq = []string{"OB LB FSD ALARM"}
	fc.listVars["ups.alarm"] = "Battery overheated"
	if err := m.pollStatus(ctx); err != nil {
		t.Fatal(err)
	}
	for _, e := range rs.events {
		if (e.Kind == EventFSD || e.Kind == EventLowBatt) && e.Snapshot.Get("ups.alarm") != "" {
			t.Errorf("%s snapshot mutated after dispatch: %v", e.Kind, e.Snapshot.Vars)
		}
	}
	if m.last.Get("ups.alarm") != "Battery overheated" {
		t.Errorf("alarm enrichment lost: %v", m.last.Vars)
	}
}

func TestMonitorDebounceDoesNotCountDispatchDelay(t *testing.T) {
	m, rs, _ := newMonitorWithStatus(t, "OL")
	m.cfg.ReplBattDebounce = time.Minute
	m.cfg.AlarmDebounce = time.Minute
	m.rbFirstSeen = time.Now().Add(-2 * time.Minute)
	m.alarmFirstSeen = m.rbFirstSeen
	m.started = true
	status := nut.ParseStatus("OL RB ALARM")
	m.prev = status
	snap := Snapshot{UPS: "ups", Status: "OL RB ALARM", Tokens: status.Tokens(), Time: m.rbFirstSeen.Add(30 * time.Second)}
	m.diffAndEmit(context.Background(), snap, status)
	if slices.Contains(rs.Kinds(), EventReplBatt) || slices.Contains(rs.Kinds(), EventAlarm) {
		t.Errorf("time after observation confirmed faults: %v", rs.Kinds())
	}
}

func TestMonitorBacksOffRepeatedPollingFailures(t *testing.T) {
	var attempts []time.Time
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	m := New(Config{UPS: "ups", StatusInterval: time.Millisecond, SnapshotInterval: time.Hour, ReconnectBackoff: 20 * time.Millisecond},
		func(context.Context) (Conn, error) {
			attempts = append(attempts, time.Now())
			if len(attempts) == 3 {
				cancel()
			}
			return &fakeConn{failGet: io.EOF}, nil
		}, nil, nil)
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 3 {
		t.Fatalf("expected two reconnects: %d attempts", len(attempts))
	}
	for i := 1; i < len(attempts); i++ {
		minimum := 20 * time.Millisecond * time.Duration(1<<(i-1))
		if elapsed := attempts[i].Sub(attempts[i-1]); elapsed < minimum {
			t.Fatalf("reconnect %d waited %v, want at least %v", i, elapsed, minimum)
		}
	}
}
