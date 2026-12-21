package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

var testID = Identity{Installation: "inst-1", Machine: "mach-1"}

func relayConfig(h Handler) Config {
	return Config{Identity: testID, Instance: "relay-a", Software: "relay test", Handler: h, Capabilities: []string{"events"}}
}

func ctrlConfig() Config { return Config{Identity: testID, Software: "controller test"} }

// splitConn hands out at most two bytes per Read, so that every frame and the
// preface arrive in pieces.
type splitConn struct{ net.Conn }

func (s splitConn) Read(p []byte) (int, error) {
	if len(p) > 2 {
		p = p[:2]
	}
	return s.Conn.Read(p)
}

func timeout(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// pair connects a controller and a relay over an in-memory duplex stream.
func pair(t *testing.T, ctrl, relay Config) (*Conn, *Conn, error, error) {
	t.Helper()
	a, b := net.Pipe()
	type res struct {
		c   *Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := Accept(timeout(t), splitConn{b}, relay)
		ch <- res{c, err}
	}()
	c, cerr := Dial(timeout(t), splitConn{a}, ctrl)
	r := <-ch
	for _, x := range []*Conn{c, r.c} {
		if x != nil {
			t.Cleanup(func() { x.Close() })
		}
	}
	return c, r.c, cerr, r.err
}

func mustPair(t *testing.T, h Handler) (*Conn, *Conn) {
	t.Helper()
	c, r, cerr, rerr := pair(t, ctrlConfig(), relayConfig(h))
	if cerr != nil || rerr != nil {
		t.Fatalf("handshake: controller %v, relay %v", cerr, rerr)
	}
	return c, r
}

// rawController speaks the protocol by hand to a relay, to send it what a
// well-behaved Conn never would.
type rawController struct {
	t    *testing.T
	r    *FrameReader
	w    *FrameWriter
	conn net.Conn
	msgs chan Message
}

func dialRaw(t *testing.T, h Handler, limits Limits) (*rawController, *Conn) {
	t.Helper()
	a, b := net.Pipe()
	cfg := relayConfig(h)
	cfg.Limits = limits
	ch := make(chan *Conn, 1)
	go func() {
		c, err := Accept(timeout(t), b, cfg)
		if err != nil {
			t.Errorf("Accept: %v", err)
		}
		ch <- c
	}()
	raw := &rawController{t: t, r: NewFrameReader(a, MaxFrameLimit), w: NewFrameWriter(a, MaxFrameLimit), conn: a, msgs: make(chan Message, 64)}
	if err := WritePreface(a); err != nil {
		t.Fatal(err)
	}
	raw.send(TypeHello, "", Hello{Min: 1, Max: 1, Role: Controller, Identity: testID, Limits: DefaultLimits})
	if err := raw.r.ReadPreface(); err != nil {
		t.Fatal(err)
	}
	if m, err := readMessage(raw.r); err != nil || m.Type != TypeWelcome {
		t.Fatalf("welcome: %v %v", m.Type, err)
	}
	relay := <-ch
	if relay == nil {
		t.FailNow()
	}
	t.Cleanup(func() { relay.Close(); a.Close() })
	go func() {
		defer close(raw.msgs)
		for {
			m, err := readMessage(raw.r)
			if err != nil {
				return
			}
			raw.msgs <- m
		}
	}()
	return raw, relay
}

func (r *rawController) send(typ Type, id string, body any) {
	r.t.Helper()
	if err := writeMessage(r.w, typ, id, body); err != nil {
		r.t.Fatalf("send %s: %v", typ, err)
	}
}

func (r *rawController) next() Message {
	r.t.Helper()
	select {
	case m, ok := <-r.msgs:
		if !ok {
			r.t.Fatal("relay closed the stream")
		}
		return m
	case <-time.After(5 * time.Second):
		r.t.Fatal("no message from the relay")
	}
	return Message{}
}

func waitDone(t *testing.T, c *Conn) error {
	t.Helper()
	select {
	case <-c.Done():
		return c.Err()
	case <-time.After(5 * time.Second):
		t.Fatal("connection did not end")
	}
	return nil
}

func echo(_ context.Context, call Call) (Reply, error) {
	return Reply{Result: call.Args}, nil
}

func TestHandshake(t *testing.T) {
	ctrl := ctrlConfig()
	ctrl.Limits = Limits{MaxFrame: 64 << 10, MaxCalls: 4}
	ctrl.Max = 3
	ctrl.Min = 1
	relay := relayConfig(nil)
	relay.Min, relay.Max = 1, 2
	c, r, cerr, rerr := pair(t, ctrl, relay)
	if cerr != nil || rerr != nil {
		t.Fatalf("handshake: %v, %v", cerr, rerr)
	}
	if c.Protocol() != 2 || r.Protocol() != 2 {
		t.Errorf("protocol = %d, %d; want 2", c.Protocol(), r.Protocol())
	}
	want := Limits{MaxFrame: 64 << 10, MaxCalls: 4, EventWindow: DefaultLimits.EventWindow, MaxBatch: DefaultLimits.MaxBatch}
	if c.Limits() != want || r.Limits() != want {
		t.Errorf("limits = %+v, %+v; want %+v", c.Limits(), r.Limits(), want)
	}
	if p := c.Peer(); p.Role != Relay || p.Instance != "relay-a" || p.Identity != testID || !p.Has("events") {
		t.Errorf("controller sees %+v", p)
	}
	if p := r.Peer(); p.Role != Controller || p.Software != "controller test" {
		t.Errorf("relay sees %+v", p)
	}
}

func TestHandshakeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ctrl  func(*Config)
		relay func(*Config)
		want  error
		code  string
	}{
		{"no common version", func(c *Config) { c.Min, c.Max = 2, 3 }, nil, ErrUnsupportedVersion, CodeUnsupportedVersion},
		{"relay too new", nil, func(c *Config) { c.Min, c.Max = 2, 2 }, ErrUnsupportedVersion, CodeUnsupportedVersion},
		{"other profile", func(c *Config) { c.Identity.Installation = "inst-2" }, nil, ErrWrongProfile, CodeWrongProfile},
		{"other machine", func(c *Config) { c.Identity.Machine = "mach-2" }, nil, ErrWrongProfile, CodeWrongMachine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, relay := ctrlConfig(), relayConfig(nil)
			if tc.ctrl != nil {
				tc.ctrl(&ctrl)
			}
			if tc.relay != nil {
				tc.relay(&relay)
			}
			c, r, cerr, rerr := pair(t, ctrl, relay)
			if c != nil || r != nil {
				t.Fatal("a connection was established")
			}
			var he *HandshakeError
			if !errors.Is(cerr, tc.want) || !errors.As(cerr, &he) || he.Code != tc.code {
				t.Errorf("controller: %v", cerr)
			}
			if !errors.Is(rerr, tc.want) {
				t.Errorf("relay: %v", rerr)
			}
			relayMax := relay.Max
			if relayMax == 0 {
				relayMax = MaxProtocol
			}
			if tc.code == CodeUnsupportedVersion && (he == nil || he.Max != relayMax) {
				t.Errorf("reject does not say what the relay speaks: %+v", he)
			}
			// Neither kind of refusal is a transport failure, which a
			// controller would retry.
			if errors.Is(cerr, ErrTransport) {
				t.Errorf("refusal reported as a transport failure: %v", cerr)
			}
		})
	}
}

// A relay that answers for another profile is refused by the controller even
// when it does not check the hello itself.
func TestControllerChecksWelcome(t *testing.T) {
	for name, welcome := range map[string]Welcome{
		"other profile": {Protocol: 1, Role: Relay, Identity: Identity{"inst-2", "mach-1"}, Instance: "x", Limits: DefaultLimits},
		"other machine": {Protocol: 1, Role: Relay, Identity: Identity{"inst-1", "mach-9"}, Instance: "x", Limits: DefaultLimits},
		"not a relay":   {Protocol: 1, Role: Controller, Identity: testID, Instance: "x", Limits: DefaultLimits},
		"version 9":     {Protocol: 9, Role: Relay, Identity: testID, Instance: "x", Limits: DefaultLimits},
		"bad limits":    {Protocol: 1, Role: Relay, Identity: testID, Instance: "x", Limits: Limits{MaxFrame: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := net.Pipe()
			go func() {
				r := NewFrameReader(b, MinFrameLimit)
				r.ReadPreface()
				readMessage(r)
				WritePreface(b)
				writeMessage(NewFrameWriter(b, MinFrameLimit), TypeWelcome, "", welcome)
			}()
			_, err := Dial(timeout(t), a, ctrlConfig())
			if err == nil {
				t.Fatal("accepted")
			}
			if errors.Is(err, ErrTransport) {
				t.Fatalf("reported as a transport failure: %v", err)
			}
		})
	}
}

func TestHandshakeGarbage(t *testing.T) {
	a, b := net.Pipe()
	go func() {
		r := NewFrameReader(b, MinFrameLimit)
		r.ReadPreface()
		readMessage(r)
		b.Write([]byte("bash: warning: setlocale: LC_ALL: cannot change locale\n"))
		b.Close()
	}()
	if _, err := Dial(timeout(t), a, ctrlConfig()); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Dial = %v, want ErrMalformed", err)
	}
}

func TestHandshakeCancelled(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := Dial(ctx, a, ctrlConfig())
	if !errors.Is(err, ErrTransport) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dial = %v", err)
	}
}

func TestCalls(t *testing.T) {
	h := HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		switch call.Op {
		case "echo":
			return Reply{Result: call.Args}, nil
		case "pending":
			return Reply{Pending: true}, nil
		case "missing":
			return Reply{}, Errorf(CodeNotFound, NotApplied, "no such run")
		case "broken":
			return Reply{}, errors.New("disk full")
		case "terminal":
			return Reply{}, Errorf(CodeFailed, Failed, "runtime exited")
		}
		return Reply{}, Errorf(CodeUnsupportedOp, NotApplied, "%s", call.Op)
	})
	c, _ := mustPair(t, h)
	ctx := timeout(t)

	got, err := c.Call(ctx, Call{Op: "echo", Args: json.RawMessage(`{"a":1}`)})
	if err != nil || string(got.Result) != `{"a":1}` || got.Pending {
		t.Errorf("echo = %+v, %v", got, err)
	}
	if got, err := c.Call(ctx, Call{Op: "pending", Operation: "op-1"}); err != nil || !got.Pending {
		t.Errorf("pending = %+v, %v", got, err)
	}
	for op, want := range map[string]Error{
		"missing":  {Code: CodeNotFound, Outcome: NotApplied},
		"broken":   {Code: CodeFailed, Outcome: Unknown},
		"terminal": {Code: CodeFailed, Outcome: Failed},
		"nope":     {Code: CodeUnsupportedOp, Outcome: NotApplied},
	} {
		_, err := c.Call(ctx, Call{Op: op})
		var e *Error
		if !errors.As(err, &e) || e.Code != want.Code || e.Outcome != want.Outcome {
			t.Errorf("%s: %v, want %+v", op, err, want)
		}
		if errors.Is(err, ErrOutcomeUnknown) != (want.Outcome == Unknown) || errors.Is(err, ErrTransport) {
			t.Errorf("%s: %v classified wrongly", op, err)
		}
	}

	// Invalid calls are refused before anything is sent.
	for _, bad := range []Call{{}, {Op: "echo", Operation: "a b"}, {Op: "echo", Run: &RunRef{Run: "r"}}, {Op: "echo", Args: json.RawMessage(`{`)}} {
		var e *Error
		if _, err := c.Call(ctx, bad); !errors.As(err, &e) || e.Outcome != NotApplied {
			t.Errorf("Call(%+v) = %v", bad, err)
		}
	}
}

func TestNoHandler(t *testing.T) {
	_, r := mustPair(t, echo2)
	// The controller has no handler: a relay's call is answered, not run.
	var e *Error
	if _, err := r.Call(timeout(t), Call{Op: "echo"}); !errors.As(err, &e) || e.Code != CodeUnsupportedOp {
		t.Fatalf("call to a controller without a handler: %v", err)
	}
}

var echo2 = HandlerFunc(echo)

func TestConcurrentCallsInterleaveWithEvents(t *testing.T) {
	release := make(chan struct{})
	h := HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		<-release
		return Reply{Result: call.Args}, nil
	})
	c, r := mustPair(t, h)
	ctx := timeout(t)
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			args := json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))
			got, err := c.Call(ctx, Call{Op: "echo", Args: args})
			if err == nil && string(got.Result) != string(args) {
				err = fmt.Errorf("call %d got %s", i, got.Result)
			}
			errs <- err
		}()
	}
	// Events flow while every call is outstanding.
	run := RunRef{Run: "r1", Generation: 1}
	go func() {
		for seq := uint64(1); seq <= 20; seq++ {
			b := Batch{Run: run, Cursor: fmt.Sprint(seq), Events: []Event{{Seq: seq, SourceKey: fmt.Sprint("k", seq), Kind: "notice", Payload: json.RawMessage(`{"text":"x"}`)}}}
			if err := r.SendEvents(ctx, b); err != nil {
				t.Errorf("SendEvents: %v", err)
				return
			}
		}
	}()
	for seq := uint64(1); seq <= 20; seq++ {
		b := <-c.Events()
		if b.Events[0].Seq != seq {
			t.Fatalf("batch %d arrived as %d", seq, b.Events[0].Seq)
		}
		if seq == 10 {
			close(release)
		}
		if err := c.Ack(Ack{Run: run, Seq: seq, Cursor: b.Cursor}); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

func TestCallCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	h := HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		if call.Op == "block" {
			started <- struct{}{}
			<-ctx.Done()
			cancelled <- struct{}{}
			return Reply{}, ctx.Err()
		}
		return Reply{Result: call.Args}, nil
	})
	ctrl := ctrlConfig()
	ctrl.Limits.MaxCalls = 1
	c, _, cerr, rerr := pair(t, ctrl, relayConfig(h))
	if cerr != nil || rerr != nil {
		t.Fatal(cerr, rerr)
	}
	ctx, cancel := context.WithCancel(timeout(t))
	go func() { <-started; cancel() }()
	_, err := c.Call(ctx, Call{Op: "block", Operation: "op-1"})
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, context.Canceled) || errors.Is(err, ErrTransport) {
		t.Fatalf("cancelled call: %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not cancelled")
	}
	// The only slot frees once the relay answers the cancelled call.
	if got, err := c.Call(timeout(t), Call{Op: "echo", Args: json.RawMessage(`1`)}); err != nil || string(got.Result) != "1" {
		t.Fatalf("call after cancellation: %v", err)
	}
	// A call that cannot get a slot before its context ends was never sent.
	ctx2, cancel2 := context.WithCancel(timeout(t))
	go c.Call(ctx2, Call{Op: "block"})
	<-started
	short, cancel3 := context.WithTimeout(timeout(t), 20*time.Millisecond)
	defer cancel3()
	if _, err := c.Call(short, Call{Op: "echo"}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("call without a slot: %v", err)
	}
	cancel2()
}

func TestDuplicateOperationIsPending(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	h := HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		started <- struct{}{}
		<-release
		return Reply{Result: json.RawMessage(`"done"`)}, nil
	})
	c, _ := mustPair(t, h)
	ctx := timeout(t)
	first := make(chan error, 1)
	go func() {
		_, err := c.Call(ctx, Call{Op: OpLaunch, Operation: "launch-1"})
		first <- err
	}()
	<-started
	_, err := c.Call(ctx, Call{Op: OpLaunch, Operation: "launch-1"})
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("second launch: %v", err)
	}
	if e.Code != CodeOperationPending || e.Outcome != StillPending {
		t.Fatalf("second launch: %+v", e)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

func TestDuplicateCallIDEndsConnection(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	raw, relay := dialRaw(t, HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return Reply{}, nil
	}), Limits{})
	raw.send(TypeCall, "c1", Call{Op: "x"})
	raw.send(TypeCall, "c1", Call{Op: "x"})
	m := raw.next()
	if m.Type != TypeGoodbye {
		t.Fatalf("got %s, want goodbye", m.Type)
	}
	if err := waitDone(t, relay); !errors.Is(err, ErrMalformed) {
		t.Fatalf("relay ended with %v", err)
	}
}

func TestMalformedInputEndsConnection(t *testing.T) {
	big := make([]byte, 4)
	big[0] = 0x7f
	for name, send := range map[string]func(*rawController){
		"not json":      func(r *rawController) { r.w.Write([]byte("rm -rf /")) },
		"unknown type":  func(r *rawController) { r.send("exec", "", map[string]string{"cmd": "id"}) },
		"second hello":  func(r *rawController) { r.send(TypeHello, "", Hello{}) },
		"oversize":      func(r *rawController) { r.conn.Write(big) },
		"bad call id":   func(r *rawController) { r.send(TypeCall, "", Call{Op: "x"}) },
		"stray reply":   func(r *rawController) { r.send(TypeReply, "c9", Reply{}) },
		"ack unsent":    func(r *rawController) { r.send(TypeAck, "", Ack{Run: RunRef{"r", 1}, Seq: 1, Cursor: "x"}) },
		"bad batch":     func(r *rawController) { r.send(TypeEvents, "", Batch{Run: RunRef{"r", 1}, Cursor: "c"}) },
		"bad payload":   func(r *rawController) { r.send(TypeEvents, "", batch(RunRef{"r", 1}, 1, 1, `"text"`)) },
		"gap in batch":  func(r *rawController) { r.send(TypeEvents, "", gapBatch()) },
		"empty message": func(r *rawController) { r.send(TypeEvents, "", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			raw, relay := dialRaw(t, echo2, Limits{})
			send(raw)
			if err := waitDone(t, relay); !errors.Is(err, ErrMalformed) {
				t.Fatalf("relay ended with %v", err)
			}
		})
	}
}

func gapBatch() Batch {
	b := batch(RunRef{"r", 1}, 1, 2, `{}`)
	b.Events[1].Seq = 5
	return b
}

func batch(run RunRef, from, n uint64, payload string) Batch {
	b := Batch{Run: run, Cursor: fmt.Sprint("after-", from+n-1)}
	for seq := from; seq < from+n; seq++ {
		b.Events = append(b.Events, Event{Seq: seq, SourceKey: fmt.Sprint("src-", seq), Kind: "message", Payload: json.RawMessage(payload)})
	}
	return b
}

func TestEventsRejectDuplicates(t *testing.T) {
	raw, relay := dialRaw(t, echo2, Limits{})
	run := RunRef{"r1", 1}
	raw.send(TypeEvents, "", batch(run, 1, 2, `{}`))
	b := <-relay.Events()
	if len(b.Events) != 2 {
		t.Fatalf("got %+v", b)
	}
	if err := relay.Ack(Ack{Run: run, Seq: 3, Cursor: "x"}); err == nil {
		t.Fatal("acknowledged an event never received")
	}
	if err := relay.Ack(Ack{Run: run, Seq: 2, Cursor: b.Cursor}); err != nil {
		t.Fatal(err)
	}
	if m := raw.next(); m.Type != TypeAck {
		t.Fatalf("got %s", m.Type)
	}
	// Another generation of the run is its own stream.
	raw.send(TypeEvents, "", batch(RunRef{"r1", 2}, 1, 1, `{}`))
	<-relay.Events()
	// The same events again break the sequence.
	raw.send(TypeEvents, "", batch(run, 2, 1, `{}`))
	if err := waitDone(t, relay); !errors.Is(err, ErrMalformed) {
		t.Fatalf("relay ended with %v", err)
	}
}

func TestEventWindow(t *testing.T) {
	ctrl, r := mustPair(t, nil)
	run := RunRef{"r1", 1}
	window := r.Limits().EventWindow
	ctx := timeout(t)
	for i := range window {
		if err := r.SendEvents(ctx, batch(run, uint64(i+1), 1, `{}`)); err != nil {
			t.Fatal(err)
		}
	}
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := r.SendEvents(short, batch(run, uint64(window+1), 1, `{}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("send past the window: %v", err)
	}
	var last Batch
	for range window {
		last = <-ctrl.Events()
	}
	// One acknowledgement covers every batch up to its seq.
	if err := ctrl.Ack(Ack{Run: run, Seq: last.Events[0].Seq, Cursor: last.Cursor}); err != nil {
		t.Fatal(err)
	}
	for i := range window {
		if err := r.SendEvents(ctx, batch(run, uint64(window+i+1), 1, `{}`)); err != nil {
			t.Fatalf("send %d after the ack: %v", i, err)
		}
	}
	// A batch that does not follow, or breaks the limits, is never sent.
	if err := r.SendEvents(ctx, batch(run, 1, 1, `{}`)); err == nil {
		t.Error("sent a batch that repeats events")
	}
	if err := r.SendEvents(ctx, batch(run, 99, uint64(r.Limits().MaxBatch+1), `{}`)); err == nil {
		t.Error("sent an oversize batch")
	}
}

func TestOverWindowFromPeerEndsConnection(t *testing.T) {
	raw, relay := dialRaw(t, echo2, Limits{EventWindow: 2})
	run := RunRef{"r1", 1}
	for seq := uint64(1); seq <= 3; seq++ {
		raw.send(TypeEvents, "", batch(run, seq, 1, `{}`))
	}
	if err := waitDone(t, relay); !errors.Is(err, ErrMalformed) {
		t.Fatalf("relay ended with %v", err)
	}
}

func TestBusyRelayRefusesExtraCalls(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	raw, _ := dialRaw(t, HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return Reply{}, nil
	}), Limits{MaxCalls: 1})
	raw.send(TypeCall, "c1", Call{Op: "x"})
	raw.send(TypeCall, "c2", Call{Op: "x"})
	m := raw.next()
	var e Error
	if m.Type != TypeError || m.ID != "c2" || json.Unmarshal(m.Body, &e) != nil || e.Code != CodeBusy || e.Outcome != NotApplied {
		t.Fatalf("got %s %s %s", m.Type, m.ID, m.Body)
	}
}

func TestTransportFailure(t *testing.T) {
	started := make(chan struct{})
	h := HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		close(started)
		<-ctx.Done()
		return Reply{}, ctx.Err()
	})
	a, b := net.Pipe()
	ch := make(chan *Conn, 1)
	go func() {
		r, err := Accept(timeout(t), b, relayConfig(h))
		if err != nil {
			t.Error(err)
		}
		ch <- r
	}()
	c, err := Dial(timeout(t), a, ctrlConfig())
	if err != nil {
		t.Fatal(err)
	}
	relay := <-ch
	go func() { <-started; b.Close() }()
	_, err = c.Call(timeout(t), Call{Op: "launch", Operation: "op-7"})
	if !errors.Is(err, ErrTransport) || !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("call over a broken link: %v", err)
	}
	var e *Error
	if errors.As(err, &e) {
		t.Fatalf("a link failure looks like an answer: %v", err)
	}
	if err := waitDone(t, c); !errors.Is(err, ErrTransport) {
		t.Fatalf("controller ended with %v", err)
	}
	waitDone(t, relay)
	if _, err := c.Call(timeout(t), Call{Op: "x"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("call after the end: %v", err)
	}
}

func TestCloseSaysGoodbye(t *testing.T) {
	c, r := mustPair(t, echo2)
	c.Close()
	if err := waitDone(t, c); !errors.Is(err, ErrClosed) {
		t.Fatalf("closer ended with %v", err)
	}
	if err := waitDone(t, r); !errors.Is(err, ErrTransport) || errors.Is(err, ErrMalformed) {
		t.Fatalf("peer ended with %v", err)
	}
	if _, ok := <-r.Events(); ok {
		t.Fatal("events still open")
	}
}

func TestOversizeReplyIsReportedNotSent(t *testing.T) {
	h := HandlerFunc(func(ctx context.Context, call Call) (Reply, error) {
		return Reply{Result: json.RawMessage(`"` + strings.Repeat("x", DefaultMaxFrame) + `"`)}, nil
	})
	c, _ := mustPair(t, h)
	var e *Error
	if _, err := c.Call(timeout(t), Call{Op: "big"}); !errors.As(err, &e) || e.Code != CodeFailed || e.Outcome != Unknown {
		t.Fatalf("oversize reply: %v", err)
	}
	if c.Err() != nil {
		t.Fatalf("connection ended: %v", c.Err())
	}
}

// dialRawRelay connects a controller Conn to a relay spoken by hand, which
// reads nothing after the handshake until the test does.
func dialRawRelay(t *testing.T, limits Limits) (*Conn, net.Conn, *FrameReader) {
	t.Helper()
	a, b := net.Pipe()
	r := NewFrameReader(b, MaxFrameLimit)
	w := NewFrameWriter(b, MaxFrameLimit)
	errc := make(chan error, 1)
	go func() {
		errc <- func() error {
			if err := r.ReadPreface(); err != nil {
				return err
			}
			if _, err := readMessage(r); err != nil {
				return err
			}
			if err := WritePreface(b); err != nil {
				return err
			}
			return writeMessage(w, TypeWelcome, "", Welcome{Protocol: 1, Role: Relay, Identity: testID, Instance: "raw", Limits: limits.withDefaults()})
		}()
	}()
	cfg := ctrlConfig()
	cfg.Limits = limits
	c, err := Dial(timeout(t), a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(); c.Close() })
	return c, b, r
}

func TestCallStopsWaitingOnABlockedStream(t *testing.T) {
	c, _, r := dialRawRelay(t, Limits{})
	// The relay reads nothing, so the first call's frame stays in the write.
	short := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	begin := time.Now()
	_, err := c.Call(short(), Call{Op: "first", Operation: "op-1"})
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call blocked in the write: %v", err)
	}
	// The second waits behind it, and is withdrawn: it never reached the peer.
	_, err = c.Call(short(), Call{Op: "second", Operation: "op-2"})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("call queued behind a blocked write: %v", err)
	}
	if d := time.Since(begin); d > 2*time.Second {
		t.Fatalf("calls outlived their deadlines by %v", d)
	}
	if c.Err() != nil {
		t.Fatalf("connection ended: %v", c.Err())
	}
	// Once the relay reads, it sees the first call and its cancel, never the
	// second.
	want := []struct {
		typ Type
		id  string
	}{{TypeCall, "c1"}, {TypeCancel, "c1"}}
	for _, w := range want {
		m, err := readMessage(r)
		if err != nil || m.Type != w.typ || m.ID != w.id {
			t.Fatalf("got %s %s %v, want %s %s", m.Type, m.ID, err, w.typ, w.id)
		}
	}
	got := make(chan Message, 1)
	go func() {
		m, _ := readMessage(r)
		got <- m
	}()
	select {
	case m := <-got:
		t.Fatalf("withdrawn call was sent: %s %s", m.Type, m.ID)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWithdrawnCallsLeaveTheQueue(t *testing.T) {
	const maxCalls = 2
	c, b, r := dialRawRelay(t, Limits{MaxCalls: maxCalls})
	short := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	// The relay reads nothing, so the first call stays in the write and
	// keeps its slot until answered; the other slot is reused below.
	ctx, cancel := context.WithCancel(timeout(t))
	errc := make(chan error, 1)
	go func() {
		_, err := c.Call(ctx, Call{Op: "first"})
		errc <- err
	}()
	waitTaken(t, c, 1)
	cancel()
	if err := <-errc; !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("first call: %v", err)
	}
	const withdrawn = 10 * maxCalls
	for i := range withdrawn {
		_, err := c.Call(short(), Call{Op: "later"})
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("call %d: %v", i, err)
		}
		c.mu.Lock()
		queued, open := len(c.queue), len(c.calls)
		c.mu.Unlock()
		if queued != 0 || open != 1 {
			t.Fatalf("after %d withdrawn calls: %d frames queued, %d calls open", i+1, queued, open)
		}
	}
	// Concurrent calls beyond the limit: each either waits for a slot or is
	// withdrawn, and the queue never holds more than the slots allow.
	var wg sync.WaitGroup
	for range 4 * maxCalls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Call(short(), Call{Op: "later"})
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("concurrent call: %v", err)
			}
			c.mu.Lock()
			queued := len(c.queue)
			c.mu.Unlock()
			if queued > maxCalls {
				t.Errorf("%d frames queued, limit %d", queued, maxCalls)
			}
		}()
	}
	wg.Wait()
	c.mu.Lock()
	queued := len(c.queue)
	c.mu.Unlock()
	if queued != 0 {
		t.Fatalf("%d withdrawn frames still queued", queued)
	}
	// Once the relay reads, it sees the first call and its cancel only.
	for _, want := range []Type{TypeCall, TypeCancel} {
		m, err := readMessage(r)
		if err != nil || m.Type != want || m.ID != "c1" {
			t.Fatalf("got %s %s %v, want %s c1", m.Type, m.ID, err, want)
		}
	}
	got := make(chan Message, 1)
	go func() {
		m, _ := readMessage(r)
		got <- m
	}()
	select {
	case m := <-got:
		t.Fatalf("withdrawn call was sent: %s %s", m.Type, m.ID)
	case <-time.After(100 * time.Millisecond):
	}
	b.Close()
}

func TestCancelDoesNotWaitOnABlockedStream(t *testing.T) {
	c, b, r := dialRawRelay(t, Limits{})
	// The relay takes the call, then stops reading while it is cancelled.
	ctx, cancel := context.WithCancel(timeout(t))
	errc := make(chan error, 1)
	go func() {
		_, err := c.Call(ctx, Call{Op: "slow"})
		errc <- err
	}()
	if m, err := readMessage(r); err != nil || m.Type != TypeCall {
		t.Fatalf("relay got %s %v", m.Type, err)
	}
	// Block the writer with a call the relay is not reading.
	go c.Call(timeout(t), Call{Op: "stuck"})
	waitTaken(t, c, 2)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled call: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel waited on the blocked stream")
	}
	// The cancel follows once the stream drains, ahead of nothing it must
	// not pass: the call it cancels was already written.
	for _, want := range []Type{TypeCall, TypeCancel} {
		if m, err := readMessage(r); err != nil || m.Type != want {
			t.Fatalf("got %s %v, want %s", m.Type, err, want)
		}
	}
	b.Close()
}

func TestEventRetryAfterOversizeBatch(t *testing.T) {
	ctrl, r := mustPair(t, nil)
	run := RunRef{"r1", 1}
	ctx := timeout(t)
	big := batch(run, 1, 2, `{"text":"`+strings.Repeat("x", DefaultMaxFrame/2)+`"}`)
	if err := r.SendEvents(ctx, big); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize batch: %v", err)
	}
	// The same seq goes again, and the refusal took nothing from the window.
	window := r.Limits().EventWindow
	for i := range window {
		short, cancel := context.WithTimeout(ctx, time.Second)
		err := r.SendEvents(short, batch(run, uint64(i+1), 1, `{}`))
		cancel()
		if err != nil {
			t.Fatalf("send %d after the refusal: %v", i+1, err)
		}
	}
	for i := range window {
		b := <-ctrl.Events()
		if b.Events[0].Seq != uint64(i+1) {
			t.Fatalf("batch %d has seq %d", i, b.Events[0].Seq)
		}
	}
	if r.Err() != nil || ctrl.Err() != nil {
		t.Fatalf("connection ended: %v %v", r.Err(), ctrl.Err())
	}
}

func TestConcurrentEventSendsKeepWireOrder(t *testing.T) {
	ctrl, r := mustPair(t, nil)
	run := RunRef{"r1", 1}
	ctx := timeout(t)
	const n = 200
	var next sync.Mutex
	seq := uint64(0)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				next.Lock()
				if seq == n {
					next.Unlock()
					return
				}
				seq++
				s := seq
				err := r.SendEvents(ctx, batch(run, s, 1, `{}`))
				next.Unlock()
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := uint64(1); i <= n; i++ {
		b := <-ctrl.Events()
		if b.Events[0].Seq != i {
			t.Fatalf("got seq %d, want %d", b.Events[0].Seq, i)
		}
		if err := ctrl.Ack(Ack{Run: run, Seq: i, Cursor: b.Cursor}); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

// gatedConn signals each Write it enters, and holds it there until let in.
type gatedConn struct {
	net.Conn
	entered chan struct{}
}

func (g gatedConn) Write(p []byte) (int, error) {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	return g.Conn.Write(p)
}

func TestAnswersWaitingToBeWrittenCountAgainstTheCallLimit(t *testing.T) {
	for _, flood := range []bool{false, true} {
		t.Run(fmt.Sprint("flood=", flood), func(t *testing.T) {
			a, b := net.Pipe()
			entered := make(chan struct{}, 1)
			cfg := relayConfig(echo2)
			cfg.Limits = Limits{MaxCalls: 2}
			ch := make(chan *Conn, 1)
			go func() {
				c, err := Accept(timeout(t), gatedConn{b, entered}, cfg)
				if err != nil {
					t.Error(err)
				}
				ch <- c
			}()
			raw := &rawController{t: t, r: NewFrameReader(a, MaxFrameLimit), w: NewFrameWriter(a, MaxFrameLimit), conn: a}
			WritePreface(a)
			raw.send(TypeHello, "", Hello{Min: 1, Max: 1, Role: Controller, Identity: testID, Limits: DefaultLimits})
			if err := raw.r.ReadPreface(); err != nil {
				t.Fatal(err)
			}
			if _, err := readMessage(raw.r); err != nil {
				t.Fatal(err)
			}
			relay := <-ch
			if relay == nil {
				t.FailNow()
			}
			t.Cleanup(func() { a.Close(); relay.Close() })
			// Forget the handshake's writes, which have all completed.
			select {
			case <-entered:
			default:
			}
			// The controller reads nothing: the first answer blocks the
			// writer, and every later one waits behind it.
			raw.send(TypeCall, "c1", Call{Op: "echo"})
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("no answer written")
			}
			raw.send(TypeCall, "c2", Call{Op: "echo"})
			raw.send(TypeCall, "c3", Call{Op: "echo"})
			// c2 and c3 fill the limit while their answers wait: the next are
			// refused, and past twice the limit the controller is cut off.
			raw.send(TypeCall, "c4", Call{Op: "echo"})
			raw.send(TypeCall, "c5", Call{Op: "echo"})
			if flood {
				raw.send(TypeCall, "c6", Call{Op: "echo"})
				if err := waitDone(t, relay); !errors.Is(err, ErrMalformed) {
					t.Fatalf("relay ended with %v", err)
				}
				return
			}
			// c2 to c5 are all held, none written, before the controller reads.
			waitServed(t, relay, 4)
			got := map[string]Type{}
			for len(got) < 5 {
				m, err := readMessage(raw.r)
				if err != nil {
					t.Fatal(err)
				}
				got[m.ID] = m.Type
				if m.Type == TypeError {
					var e Error
					if json.Unmarshal(m.Body, &e) != nil || e.Code != CodeBusy {
						t.Fatalf("%s: %s", m.ID, m.Body)
					}
				}
			}
			want := map[string]Type{"c1": TypeReply, "c2": TypeReply, "c3": TypeReply, "c4": TypeError, "c5": TypeError}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			// Once answered, the limit is free again.
			raw.send(TypeCall, "c7", Call{Op: "echo"})
			if m, err := readMessage(raw.r); err != nil || m.Type != TypeReply || m.ID != "c7" {
				t.Fatalf("got %s %s %v", m.Type, m.ID, err)
			}
		})
	}
}

// waitTaken waits until c has n calls of its own open and the writer has
// taken every queued frame.
func waitTaken(t *testing.T, c *Conn, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		ok := len(c.calls) == n && len(c.queue) == 0
		c.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the writer did not take the queued frames")
}

// waitServed waits until c holds n of the peer's calls.
func waitServed(t *testing.T, c *Conn, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		got := len(c.served)
		c.mu.Unlock()
		if got == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("the relay does not hold %d calls", n)
}

// writeBatch sends a batch as a raw relay.
func writeBatch(t *testing.T, w *FrameWriter, b Batch) {
	t.Helper()
	if err := writeMessage(w, TypeEvents, "", b); err != nil {
		t.Fatal(err)
	}
}

func ackState(c *Conn) (pending, held int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.acks), c.ackHeld
}

func TestRepeatedAcksStayWithinTheWindow(t *testing.T) {
	const window = 2
	c, b, r := dialRawRelay(t, Limits{EventWindow: window})
	w := NewFrameWriter(b, MaxFrameLimit)
	const runs = 5 * window
	acks := make([]Ack, runs)
	for i := range runs {
		run := RunRef{fmt.Sprint("r", i), 1}
		writeBatch(t, w, batch(run, 1, 1, `{}`))
		got := <-c.Events()
		acks[i] = Ack{Run: run, Seq: 1, Cursor: got.Cursor}
		if err := c.Ack(acks[i]); err != nil {
			t.Fatal(err)
		}
		if m, err := readMessage(r); err != nil || m.Type != TypeAck {
			t.Fatalf("got %s %v, want ack", m.Type, err)
		}
	}
	// The relay stops reading while a call is being written.
	go c.Call(timeout(t), Call{Op: "stuck"})
	waitTaken(t, c, 1)
	// Repeating acks of every run generation so far queues nothing.
	for i, a := range acks {
		if err := c.Ack(a); err == nil {
			t.Fatalf("repeated ack %d was accepted", i)
		}
		if pending, held := ackState(c); pending != 0 || held != 0 {
			t.Fatalf("after repeated ack %d: %d acks queued holding %d batches", i, pending, held)
		}
	}
	// New batches are acknowledged into one entry per run generation, and
	// the acks waiting to be written keep their batches in the window.
	run := RunRef{"fresh", 1}
	var last Ack
	for seq := uint64(1); seq <= window; seq++ {
		writeBatch(t, w, batch(run, seq, 1, `{}`))
		got := <-c.Events()
		last = Ack{Run: run, Seq: seq, Cursor: got.Cursor}
		if err := c.Ack(last); err != nil {
			t.Fatal(err)
		}
		if pending, held := ackState(c); pending != 1 || held != int(seq) {
			t.Fatalf("after batch %d: %d acks queued holding %d batches", seq, pending, held)
		}
	}
	// Once the relay reads, it gets the call and one ack for both batches.
	if m, err := readMessage(r); err != nil || m.Type != TypeCall {
		t.Fatalf("got %s %v, want call", m.Type, err)
	}
	m, err := readMessage(r)
	var a Ack
	if err == nil {
		err = decodeBody(m, &a)
	}
	if err != nil || m.Type != TypeAck || a != last {
		t.Fatalf("got %s %+v %v, want ack %+v", m.Type, a, err, last)
	}
	if pending, held := ackState(c); pending != 0 || held != 0 {
		t.Fatalf("after the write: %d acks queued holding %d batches", pending, held)
	}
	if c.Err() != nil {
		t.Fatal(c.Err())
	}
}

func TestBatchPastAWindowHeldByUnwrittenAcksEndsConnection(t *testing.T) {
	const window = 2
	c, b, _ := dialRawRelay(t, Limits{EventWindow: window})
	w := NewFrameWriter(b, MaxFrameLimit)
	go c.Call(timeout(t), Call{Op: "stuck"})
	waitTaken(t, c, 1)
	run := RunRef{"r1", 1}
	for seq := uint64(1); seq <= window; seq++ {
		writeBatch(t, w, batch(run, seq, 1, `{}`))
		got := <-c.Events()
		if err := c.Ack(Ack{Run: run, Seq: seq, Cursor: got.Cursor}); err != nil {
			t.Fatal(err)
		}
	}
	// The relay has read none of the acks, so its window is still full.
	writeBatch(t, w, batch(RunRef{"r2", 1}, 1, 1, `{}`))
	if err := waitDone(t, c); !errors.Is(err, ErrMalformed) {
		t.Fatalf("controller ended with %v", err)
	}
}

func TestAckMustNameABatchEndAndItsCursor(t *testing.T) {
	ctrl, r := mustPair(t, nil)
	run := RunRef{"r1", 1}
	ctx := timeout(t)
	for _, b := range []Batch{batch(run, 1, 2, `{}`), batch(run, 3, 2, `{}`)} {
		if err := r.SendEvents(ctx, b); err != nil {
			t.Fatal(err)
		}
		<-ctrl.Events()
	}
	for name, a := range map[string]Ack{
		"inside a batch":     {Run: run, Seq: 1, Cursor: "after-2"},
		"other cursor":       {Run: run, Seq: 2, Cursor: "elsewhere"},
		"earlier cursor":     {Run: run, Seq: 4, Cursor: "after-2"},
		"other generation":   {Run: RunRef{"r1", 2}, Seq: 2, Cursor: "after-2"},
		"past what was sent": {Run: run, Seq: 6, Cursor: "after-6"},
	} {
		if err := ctrl.Ack(a); err == nil {
			t.Errorf("%s: accepted %+v", name, a)
		}
	}
	ctrl.mu.Lock()
	unacked := len(ctrl.received)
	ctrl.mu.Unlock()
	if unacked != 2 {
		t.Fatalf("refused acks changed state: %d batches unacknowledged", unacked)
	}
	// A valid ack at the end of the second batch releases both.
	if err := ctrl.Ack(Ack{Run: run, Seq: 4, Cursor: "after-4"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		sent := len(r.sent)
		r.mu.Unlock()
		if sent == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay still holds %d batches", sent)
		}
		time.Sleep(time.Millisecond)
	}
	if err := ctrl.Ack(Ack{Run: run, Seq: 4, Cursor: "after-4"}); err == nil {
		t.Error("accepted a repeated ack")
	}
	if r.Err() != nil || ctrl.Err() != nil {
		t.Fatalf("connection ended: %v %v", r.Err(), ctrl.Err())
	}
}

func TestAckFromPeerMustNameABatchEndAndItsCursor(t *testing.T) {
	run := RunRef{"r1", 1}
	setup := func(t *testing.T) (*rawController, *Conn) {
		raw, relay := dialRaw(t, echo2, Limits{})
		for _, b := range []Batch{batch(run, 1, 2, `{}`), batch(run, 3, 2, `{}`)} {
			if err := relay.SendEvents(timeout(t), b); err != nil {
				t.Fatal(err)
			}
			if m := raw.next(); m.Type != TypeEvents {
				t.Fatalf("got %s", m.Type)
			}
		}
		return raw, relay
	}
	for name, acks := range map[string][]Ack{
		"inside a batch": {{Run: run, Seq: 1, Cursor: "after-2"}},
		"other cursor":   {{Run: run, Seq: 2, Cursor: "elsewhere"}},
		"earlier cursor": {{Run: run, Seq: 4, Cursor: "after-2"}},
		"repeat":         {{Run: run, Seq: 2, Cursor: "after-2"}, {Run: run, Seq: 2, Cursor: "after-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			raw, relay := setup(t)
			for _, a := range acks {
				raw.send(TypeAck, "", a)
			}
			if err := waitDone(t, relay); !errors.Is(err, ErrMalformed) {
				t.Fatalf("relay ended with %v", err)
			}
		})
	}
	t.Run("cumulative", func(t *testing.T) {
		raw, relay := setup(t)
		raw.send(TypeAck, "", Ack{Run: run, Seq: 4, Cursor: "after-4"})
		// Both batches are released: the whole window is free again.
		ctx := timeout(t)
		for i := range relay.Limits().EventWindow {
			short, cancel := context.WithTimeout(ctx, time.Second)
			err := relay.SendEvents(short, batch(run, uint64(5+i), 1, `{}`))
			cancel()
			if err != nil {
				t.Fatalf("send %d after the ack: %v", i, err)
			}
		}
		if relay.Err() != nil {
			t.Fatal(relay.Err())
		}
	})
}

func TestInvalidUTF8IsRefusedBeforeQueueing(t *testing.T) {
	ctrl, r := mustPair(t, nil)
	run := RunRef{"r1", 1}
	ctx := timeout(t)
	bad := string([]byte{0xff})
	for name, mutate := range map[string]func(*Batch){
		"cursor":     func(b *Batch) { b.Cursor = "c-" + bad },
		"kind":       func(b *Batch) { b.Events[0].Kind = bad },
		"source key": func(b *Batch) { b.Events[0].SourceKey = bad },
	} {
		b := batch(run, 1, 1, `{}`)
		mutate(&b)
		if err := r.SendEvents(ctx, b); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Fatalf("%s: invalid UTF-8 accepted: %v", name, err)
		}
	}
	r.mu.Lock()
	sent, queued := len(r.sent), len(r.queue)
	_, committed := r.sendLast[run]
	r.mu.Unlock()
	if sent != 0 || queued != 0 || committed {
		t.Fatalf("refusals changed state: sent %d, queued %d, seq committed %v", sent, queued, committed)
	}
	// The same seq goes again with a valid cursor and is acknowledged.
	if err := r.SendEvents(ctx, batch(run, 1, 1, `{}`)); err != nil {
		t.Fatal(err)
	}
	b := <-ctrl.Events()
	if b.Events[0].Seq != 1 || b.Cursor != "after-1" {
		t.Fatalf("received %+v", b)
	}
	if err := ctrl.Ack(Ack{Run: run, Seq: 1, Cursor: "after-" + bad}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("ack with invalid UTF-8 cursor: %v", err)
	}
	if err := ctrl.Ack(Ack{Run: run, Seq: 1, Cursor: b.Cursor}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		sent := len(r.sent)
		r.mu.Unlock()
		if sent == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay still holds %d batches", sent)
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := ctrl.Call(ctx, Call{Op: "op-" + bad}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("call with invalid UTF-8 op: %v", err)
	}
	if r.Err() != nil || ctrl.Err() != nil {
		t.Fatalf("connection ended: %v %v", r.Err(), ctrl.Err())
	}
}

// A consumer owns a delivered batch's events and may change them at once;
// the connection keeps the wire endpoint for acknowledgement and sequencing.
func TestConsumerMayChangeDeliveredEvents(t *testing.T) {
	ctrl, r := mustPair(t, nil)
	run := RunRef{"r1", 1}
	ctx := timeout(t)
	for round := uint64(0); round < 20; round++ {
		from := round*3 + 1
		if err := r.SendEvents(ctx, batch(run, from, 3, `{}`)); err != nil {
			t.Fatal(err)
		}
		b := <-ctrl.Events()
		end, cursor := b.Events[2].Seq, b.Cursor
		for i := range b.Events {
			b.Events[i].Seq = 1000 + uint64(i) // local numbering
		}
		if end != from+2 {
			t.Fatalf("round %d: end seq %d", round, end)
		}
		if err := ctrl.Ack(Ack{Run: run, Seq: end, Cursor: cursor}); err != nil {
			t.Fatalf("round %d: ack of the wire endpoint: %v", round, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		sent := len(r.sent)
		r.mu.Unlock()
		if sent == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay still holds %d batches", sent)
		}
		time.Sleep(time.Millisecond)
	}
	if r.Err() != nil || ctrl.Err() != nil {
		t.Fatalf("connection ended: %v %v", r.Err(), ctrl.Err())
	}
}

func TestNextAck(t *testing.T) {
	ctrl, r := mustPair(t, nil)
	ctx := timeout(t)
	a, b := RunRef{"r1", 1}, RunRef{"r2", 1}
	for _, x := range []Batch{batch(a, 1, 1, `{}`), batch(a, 2, 1, `{}`), batch(b, 1, 1, `{}`)} {
		if err := r.SendEvents(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		x := <-ctrl.Events()
		if err := ctrl.Ack(Ack{Run: x.Run, Seq: x.Events[0].Seq, Cursor: x.Cursor}); err != nil {
			t.Fatal(err)
		}
	}
	// Each generation's latest ack arrives; an earlier one may be covered by it.
	last := map[RunRef]uint64{}
	for last[a] != 2 || last[b] != 1 {
		got, err := r.NextAck(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got.Seq <= last[got.Run] || got.Cursor != fmt.Sprint("after-", got.Seq) {
			t.Fatalf("ack %+v after %d", got, last[got.Run])
		}
		last[got.Run] = got.Seq
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := r.NextAck(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("with none left: %v", err)
	}
	ctrl.Close()
	if _, err := r.NextAck(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("after the end: %v", err)
	}
}

func TestReplySentPrecedesWhatFollows(t *testing.T) {
	var relay *Conn
	ready := make(chan struct{})
	run := RunRef{"r1", 1}
	raw, r := dialRaw(t, HandlerFunc(func(ctx context.Context, _ Call) (Reply, error) {
		<-ready
		return Reply{Sent: func() { go relay.SendEvents(context.Background(), batch(run, 1, 1, `{}`)) }}, nil
	}), Limits{})
	relay = r
	close(ready)
	raw.send(TypeCall, "c1", Call{Op: "x"})
	if m := raw.next(); m.Type != TypeReply {
		t.Fatalf("first message is %s", m.Type)
	}
	if m := raw.next(); m.Type != TypeEvents {
		t.Fatalf("second message is %s", m.Type)
	}
}
