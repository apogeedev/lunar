package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Handler performs the calls a peer makes. ServeCall runs on its own goroutine,
// at most Limits.MaxCalls at a time, and ctx ends when the caller cancels or
// the connection ends.
//
// Return an *Error to say what a failure did; any other error is reported as
// CodeFailed with an Unknown outcome, or CodeCancelled once ctx is done. Look
// Op up in a fixed table: never run or interpolate anything a call carries.
type Handler interface {
	ServeCall(ctx context.Context, call Call) (Reply, error)
}

// HandlerFunc is a function that is a Handler.
type HandlerFunc func(ctx context.Context, call Call) (Reply, error)

func (f HandlerFunc) ServeCall(ctx context.Context, call Call) (Reply, error) { return f(ctx, call) }

// Config is one side's part of a connection.
type Config struct {
	// Identity is, for the controller, the relay it expects; for the relay,
	// its own.
	Identity Identity
	// Instance is the relay process's ID. Only the relay sets it.
	Instance     string
	Software     string
	Capabilities []string
	// Limits left at zero take DefaultLimits.
	Limits Limits
	// Min and Max default to MinProtocol and MaxProtocol.
	Min, Max int
	// Handler serves the peer's calls; without one every call is answered
	// CodeUnsupportedOp.
	Handler Handler
}

// Peer is what the other side said of itself in the handshake.
type Peer struct {
	Role         Role
	Identity     Identity
	Instance     string
	Software     string
	Capabilities []string
}

// Has reports whether the peer advertised a capability.
func (p Peer) Has(capability string) bool { return slices.Contains(p.Capabilities, capability) }

// goodbyeGrace bounds the wait for a goodbye to be written as a connection ends.
const goodbyeGrace = time.Second

func (cfg Config) normalize(role Role) (Config, error) {
	cfg.Limits = cfg.Limits.withDefaults()
	if err := cfg.Limits.validate(); err != nil {
		return cfg, err
	}
	if cfg.Min == 0 && cfg.Max == 0 {
		cfg.Min, cfg.Max = MinProtocol, MaxProtocol
	}
	if cfg.Min < 1 || cfg.Max < cfg.Min {
		return cfg, fmt.Errorf("protocol versions %d to %d are not a range", cfg.Min, cfg.Max)
	}
	if err := cfg.Identity.validate(); err != nil {
		return cfg, err
	}
	if role == Relay {
		if err := ValidID(cfg.Instance); err != nil {
			return cfg, fmt.Errorf("instance: %w", err)
		}
	}
	if len(cfg.Software) > maxSoftwareLen {
		return cfg, fmt.Errorf("software description longer than %d bytes", maxSoftwareLen)
	}
	return cfg, validCapabilities(cfg.Capabilities)
}

// Dial opens a connection from the controller over rw, which it then owns. It
// returns a *HandshakeError when the relay refuses, or is another relay than
// cfg.Identity names. Ending ctx aborts the handshake, not the connection.
func Dial(ctx context.Context, rw io.ReadWriteCloser, cfg Config) (*Conn, error) {
	cfg, err := cfg.normalize(Controller)
	if err != nil {
		rw.Close()
		return nil, fmt.Errorf("relay config: %w", err)
	}
	r := NewFrameReader(rw, MinFrameLimit)
	w := NewFrameWriter(rw, MinFrameLimit)
	stop := closeOnDone(ctx, rw)
	var welcome Welcome
	err = func() error {
		if err := WritePreface(rw); err != nil {
			return err
		}
		hello := Hello{Min: cfg.Min, Max: cfg.Max, Role: Controller, Identity: cfg.Identity,
			Software: cfg.Software, Capabilities: cfg.Capabilities, Limits: cfg.Limits}
		if err := writeMessage(w, TypeHello, "", hello); err != nil {
			return err
		}
		if err := r.ReadPreface(); err != nil {
			return err
		}
		m, err := readMessage(r)
		if err != nil {
			return err
		}
		switch m.Type {
		case TypeReject:
			var rej Reject
			if err := decodeBody(m, &rej); err != nil {
				return err
			}
			return &HandshakeError{Code: clip(rej.Code, maxCodeLen), Message: clip(rej.Message, maxMessageLen), Min: rej.Min, Max: rej.Max}
		case TypeWelcome:
		default:
			return fmt.Errorf("%w: expected welcome, got %q", ErrMalformed, clip(string(m.Type), maxCodeLen))
		}
		if err := decodeBody(m, &welcome); err != nil {
			return err
		}
		switch {
		case welcome.Role != Relay:
			return &HandshakeError{Code: CodeWrongRole, Message: "the peer is not a relay"}
		case welcome.Protocol < cfg.Min || welcome.Protocol > cfg.Max:
			return &HandshakeError{Code: CodeUnsupportedVersion, Message: fmt.Sprintf("the relay chose version %d", welcome.Protocol)}
		case welcome.Identity.Installation != cfg.Identity.Installation:
			return &HandshakeError{Code: CodeWrongProfile, Message: "the relay belongs to another profile installation"}
		case welcome.Identity.Machine != cfg.Identity.Machine:
			return &HandshakeError{Code: CodeWrongMachine, Message: "the relay belongs to another machine record"}
		}
		if err := ValidID(welcome.Instance); err != nil {
			return fmt.Errorf("%w: relay instance: %v", ErrMalformed, err)
		}
		if err := welcome.Limits.validate(); err != nil {
			return fmt.Errorf("%w: relay limits: %v", ErrMalformed, err)
		}
		if err := validCapabilities(welcome.Capabilities); err != nil {
			return fmt.Errorf("%w: relay capabilities: %v", ErrMalformed, err)
		}
		return nil
	}()
	if err = stop(err); err != nil {
		rw.Close()
		return nil, err
	}
	peer := Peer{Role: Relay, Identity: welcome.Identity, Instance: welcome.Instance,
		Software: clip(welcome.Software, maxSoftwareLen), Capabilities: welcome.Capabilities}
	return start(rw, r, w, cfg, welcome.Protocol, cfg.Limits.min(welcome.Limits), peer), nil
}

// Accept answers a controller's handshake on rw, which it then owns, as the
// relay cfg describes. A controller asking for another profile installation
// or machine, or sharing no version, is sent Reject and refused with a
// *HandshakeError.
func Accept(ctx context.Context, rw io.ReadWriteCloser, cfg Config) (*Conn, error) {
	cfg, err := cfg.normalize(Relay)
	if err != nil {
		rw.Close()
		return nil, fmt.Errorf("relay config: %w", err)
	}
	r := NewFrameReader(rw, MinFrameLimit)
	w := NewFrameWriter(rw, MinFrameLimit)
	stop := closeOnDone(ctx, rw)
	var hello Hello
	var version int
	err = func() error {
		if err := r.ReadPreface(); err != nil {
			return err
		}
		m, err := readMessage(r)
		if err != nil {
			return err
		}
		if m.Type != TypeHello {
			return fmt.Errorf("%w: expected hello, got %q", ErrMalformed, clip(string(m.Type), maxCodeLen))
		}
		if err := decodeBody(m, &hello); err != nil {
			return err
		}
		if err := WritePreface(rw); err != nil {
			return err
		}
		reject := func(code, msg string) error {
			rej := Reject{Code: code, Message: msg, Min: cfg.Min, Max: cfg.Max}
			if err := writeMessage(w, TypeReject, "", rej); err != nil {
				return err
			}
			return &HandshakeError{Code: code, Message: msg}
		}
		version = min(cfg.Max, hello.Max)
		switch {
		case hello.Role != Controller:
			return reject(CodeWrongRole, "only a controller may open a relay connection")
		case hello.Min < 1 || hello.Max < hello.Min || version < max(cfg.Min, hello.Min):
			return reject(CodeUnsupportedVersion, fmt.Sprintf("the controller speaks versions %d to %d", hello.Min, hello.Max))
		case hello.Identity.Installation != cfg.Identity.Installation:
			return reject(CodeWrongProfile, "this relay belongs to another profile installation")
		case hello.Identity.Machine != cfg.Identity.Machine:
			return reject(CodeWrongMachine, "this relay belongs to another machine record")
		}
		if err := hello.Limits.validate(); err != nil {
			return reject(CodeMalformed, "limits: "+err.Error())
		}
		if err := validCapabilities(hello.Capabilities); err != nil {
			return reject(CodeMalformed, "capabilities: "+err.Error())
		}
		welcome := Welcome{Protocol: version, Role: Relay, Identity: cfg.Identity, Instance: cfg.Instance,
			Software: cfg.Software, Capabilities: cfg.Capabilities, Limits: cfg.Limits}
		return writeMessage(w, TypeWelcome, "", welcome)
	}()
	if err = stop(err); err != nil {
		rw.Close()
		return nil, err
	}
	peer := Peer{Role: Controller, Identity: hello.Identity, Software: clip(hello.Software, maxSoftwareLen), Capabilities: hello.Capabilities}
	return start(rw, r, w, cfg, version, cfg.Limits.min(hello.Limits), peer), nil
}

// closeOnDone closes rw if ctx ends before the returned stop is called. stop
// reports ctx's error in place of the transport error that closing caused.
func closeOnDone(ctx context.Context, rw io.Closer) (stop func(error) error) {
	finished := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		select {
		case <-ctx.Done():
			rw.Close()
		case <-finished:
		}
	}()
	return func(err error) error {
		close(finished)
		<-closed
		if ctx.Err() != nil {
			if err == nil {
				return fmt.Errorf("%w: handshake: %w", ErrTransport, ctx.Err())
			}
			if errors.Is(err, ErrTransport) {
				return fmt.Errorf("%w: handshake: %w", ErrTransport, ctx.Err())
			}
		}
		return err
	}
}

// Conn is an established relay connection. Its methods are safe for
// concurrent use.
//
// After the handshake one goroutine writes every frame, from queues each
// bounded by its own budget: this side's calls by their slots, cancels by the
// calls they cancel, event batches by the window, answers by the calls served,
// acknowledgements by the batches they release, which count against the
// receive window until the writer takes them. Nothing waits on the stream
// while holding the connection's state, and a caller whose context ends stops
// waiting for its frame to be written.
type Conn struct {
	rw       io.ReadWriteCloser
	r        *FrameReader
	w        *FrameWriter
	protocol int
	limits   Limits
	peer     Peer
	handler  Handler

	// slots bounds this side's calls in flight; window its unacknowledged
	// batches.
	slots  chan struct{}
	window chan struct{}
	events chan Batch

	mu     sync.Mutex
	nextID uint64
	calls  map[string]*outgoing
	// served holds each call of the peer's from its arrival until the writer
	// takes its answer, so its ID stays reserved and it counts against the
	// call limit until then.
	served map[string]*served
	ops    map[string]bool
	// sent and received are unacknowledged batches; sendLast and recvLast the
	// last seq sent and received of each run generation. ackHeld counts the
	// received batches acknowledged by an ack the writer has not yet taken:
	// the peer still holds them against its window.
	sent     []batchMark
	received []batchMark
	sendLast map[RunRef]uint64
	recvLast map[RunRef]uint64
	ackHeld  int
	// acked is the peer's latest ack of each run generation that NextAck has
	// not returned yet; ackWake tells NextAck there is one.
	acked   map[RunRef]Ack
	ackWake chan struct{}

	// The writer's queues: goodbye first, then cancels, acknowledgements and
	// the frames in order. wake tells the writer there is more.
	goodbye *frame
	cancels []string
	acks    map[RunRef]pendingAck
	queue   []*frame
	wake    chan struct{}

	// leaving is why this side is ending the connection, once it is.
	leaving error

	done    chan struct{}
	errOnce sync.Once
	err     error
}

// batchMark is an unacknowledged batch: its run generation, the seq of its
// last event and its cursor, which an ack of that batch must repeat.
type batchMark struct {
	run    RunRef
	last   uint64
	cursor string
}

// pendingAck is an ack not yet taken by the writer, and how many received
// batches it releases.
type pendingAck struct {
	ack     Ack
	batches int
}

type outgoing struct {
	ch chan result
}

type result struct {
	reply Reply
	err   error
}

// served is a peer's call: running, or refused or answered and waiting to be
// written. cancel is nil for a refusal.
type served struct {
	cancel context.CancelFunc
}

// frame is an encoded message waiting for the writer. Once taken it is being
// written and can no longer be withdrawn; until then its sender may remove it
// from the queue. taken is set under Conn.mu.
type frame struct {
	raw []byte
	// written, if not nil, receives the outcome of the write.
	written chan error
	// onTake runs under Conn.mu as the writer takes the frame.
	onTake func()
	taken  bool
}

func start(rw io.ReadWriteCloser, r *FrameReader, w *FrameWriter, cfg Config, version int, limits Limits, peer Peer) *Conn {
	r.SetMax(limits.MaxFrame)
	w.SetMax(limits.MaxFrame)
	c := &Conn{
		rw: rw, r: r, w: w, protocol: version, limits: limits, peer: peer, handler: cfg.Handler,
		slots:    make(chan struct{}, limits.MaxCalls),
		window:   make(chan struct{}, limits.EventWindow),
		events:   make(chan Batch, limits.EventWindow),
		calls:    map[string]*outgoing{},
		served:   map[string]*served{},
		ops:      map[string]bool{},
		sendLast: map[RunRef]uint64{},
		recvLast: map[RunRef]uint64{},
		acks:     map[RunRef]pendingAck{},
		acked:    map[RunRef]Ack{},
		ackWake:  make(chan struct{}, 1),
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	go c.readLoop()
	go c.writeLoop()
	return c
}

// Protocol is the negotiated protocol version.
func (c *Conn) Protocol() int { return c.protocol }

// Limits are the negotiated limits, which both sides keep to.
func (c *Conn) Limits() Limits { return c.limits }

// Peer is what the other side said of itself.
func (c *Conn) Peer() Peer { return c.peer }

// Done is closed when the connection has ended.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err is why the connection ended, or nil while it is open: ErrClosed after
// Close, ErrTransport for a broken stream, ErrMalformed for a protocol
// violation by either side.
func (c *Conn) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Close ends the connection. Calls in flight return ErrClosed.
func (c *Conn) Close() error {
	c.leave(Goodbye{Code: CodeClosing}, ErrClosed)
	return nil
}

// Events delivers the peer's event batches, in order. It is closed when the
// connection ends. Ack each batch once it is stored: the peer sends no more
// than Limits.EventWindow unacknowledged batches.
func (c *Conn) Events() <-chan Batch { return c.events }

func (c *Conn) shutdown(err error) {
	c.errOnce.Do(func() {
		c.mu.Lock()
		if c.leaving != nil {
			// Whatever the goodbye caused is not why the connection ended.
			err = c.leaving
		}
		c.err = err
		close(c.done)
		for _, s := range c.served {
			if s.cancel != nil {
				s.cancel()
			}
		}
		c.mu.Unlock()
		c.rw.Close()
	})
}

// isDone reports whether the connection has ended.
func (c *Conn) isDone() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// fail ends the connection for a protocol violation, telling the peer why.
func (c *Conn) fail(err error) {
	c.leave(Goodbye{Code: CodeMalformed, Message: clip(err.Error(), maxMessageLen)}, err)
}

// leave says goodbye ahead of anything else queued, waits a moment for it to
// be written, and ends the connection with err.
func (c *Conn) leave(g Goodbye, err error) {
	if c.isDone() {
		return
	}
	raw, encErr := c.encode(TypeGoodbye, "", g)
	c.mu.Lock()
	first := c.leaving == nil
	if first {
		c.leaving = err
	}
	var written chan error
	if first && encErr == nil {
		written = make(chan error, 1)
		c.goodbye = &frame{raw: raw, written: written}
	}
	c.mu.Unlock()
	if written != nil {
		c.poke()
		select {
		case <-written:
		case <-c.done:
		case <-time.After(goodbyeGrace):
		}
	}
	c.shutdown(err)
}

// encode makes a message's frame, refusing one over the negotiated limit with
// ErrFrameTooLarge before anything is queued.
func (c *Conn) encode(typ Type, id string, body any) ([]byte, error) {
	raw, err := encodeMessage(typ, id, body)
	if err != nil {
		return nil, err
	}
	if len(raw) > c.limits.MaxFrame {
		return nil, fmt.Errorf("%w: %s of %d bytes, limit %d", ErrFrameTooLarge, typ, len(raw), c.limits.MaxFrame)
	}
	return raw, nil
}

// enqueue adds f to the writer's queue. Call with c.mu held. It reports false
// once the connection has ended.
func (c *Conn) enqueue(f *frame) bool {
	if c.isDone() || c.leaving != nil {
		return false
	}
	c.queue = append(c.queue, f)
	c.poke()
	return true
}

func (c *Conn) poke() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// take hands the writer its next frame, or nil. Call with c.mu held.
func (c *Conn) take() (f *frame, last bool) {
	if c.goodbye != nil {
		f, c.goodbye = c.goodbye, nil
		return f, true
	}
	if c.leaving != nil {
		return nil, false
	}
	if len(c.cancels) > 0 {
		id := c.cancels[0]
		c.cancels = slices.Delete(c.cancels, 0, 1)
		raw, _ := encodeMessage(TypeCancel, id, nil)
		return &frame{raw: raw}, false
	}
	for run, p := range c.acks {
		delete(c.acks, run)
		c.ackHeld -= p.batches
		raw, _ := encodeMessage(TypeAck, "", p.ack)
		return &frame{raw: raw}, false
	}
	if len(c.queue) > 0 {
		f = c.queue[0]
		c.queue[0] = nil
		c.queue = c.queue[1:]
		f.taken = true
		if f.onTake != nil {
			f.onTake()
		}
		return f, false
	}
	return nil, false
}

func (c *Conn) writeLoop() {
	for {
		c.mu.Lock()
		f, last := c.take()
		c.mu.Unlock()
		if f == nil {
			select {
			case <-c.wake:
				continue
			case <-c.done:
				return
			}
		}
		err := c.w.Write(f.raw)
		if f.written != nil {
			f.written <- err
		}
		if err != nil {
			c.shutdown(err)
			return
		}
		if last {
			return
		}
	}
}

func (c *Conn) closedErr() error {
	if errors.Is(c.err, ErrClosed) {
		return c.err
	}
	return fmt.Errorf("%w: %w", ErrClosed, c.err)
}

// endedErr is why the connection ended, for an operation that saw it end. It
// waits for the end to be recorded, as leave queues its goodbye first.
func (c *Conn) endedErr() error {
	<-c.done
	return c.closedErr()
}

// Call performs call on the peer and waits for its answer. A Reply with
// Pending set was accepted and has not finished. A failure the peer reports is
// an *Error, whose Outcome says what it did. When ctx ends after the call may
// have reached the peer, a cancel is sent and the error wraps
// ErrOutcomeUnknown and ctx's error; when the transport fails first,
// ErrOutcomeUnknown and ErrTransport. Either way ask again by call.Operation.
// An error that wraps neither, such as ctx's error alone while the call waited
// for a slot or behind other frames, means nothing reached the peer.
func (c *Conn) Call(ctx context.Context, call Call) (Reply, error) {
	if err := validateCall(call); err != nil {
		return Reply{}, &Error{Code: CodeInvalidArgs, Outcome: NotApplied, Message: err.Error()}
	}
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return Reply{}, ctx.Err()
	case <-c.done:
		return Reply{}, c.closedErr()
	}
	c.mu.Lock()
	c.nextID++
	id := "c" + strconv.FormatUint(c.nextID, 10)
	c.mu.Unlock()
	raw, err := c.encode(TypeCall, id, call)
	if err != nil {
		<-c.slots
		return Reply{}, err
	}
	out := &outgoing{ch: make(chan result, 1)}
	f := &frame{raw: raw, written: make(chan error, 1)}
	c.mu.Lock()
	c.calls[id] = out
	queued := c.enqueue(f)
	if !queued {
		delete(c.calls, id)
	}
	c.mu.Unlock()
	if !queued {
		<-c.slots
		return Reply{}, c.endedErr()
	}

	// withdraw takes the call back if the writer has not taken it, and
	// reports whether it did. The frame leaves the queue before the slot is
	// returned, so the queue never holds more calls than there are slots.
	withdraw := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if f.taken {
			return false
		}
		if i := slices.Index(c.queue, f); i >= 0 {
			c.queue = slices.Delete(c.queue, i, i+1)
		}
		delete(c.calls, id)
		<-c.slots
		return true
	}
	// cancel asks the peer to stop a call it may have. The slot stays taken
	// until the peer answers, as the call still counts against its limit
	// until then.
	cancel := func() error {
		c.mu.Lock()
		if _, open := c.calls[id]; open && c.leaving == nil && !c.isDone() {
			c.cancels = append(c.cancels, id)
			c.poke()
		}
		c.mu.Unlock()
		return fmt.Errorf("%w: %w", ErrOutcomeUnknown, ctx.Err())
	}
	select {
	case err := <-f.written:
		if err != nil {
			return c.lost(out)
		}
	case <-ctx.Done():
		if withdraw() {
			return Reply{}, ctx.Err()
		}
		return Reply{}, cancel()
	case <-c.done:
		if withdraw() {
			return Reply{}, c.closedErr()
		}
		return c.lost(out)
	}
	select {
	case r := <-out.ch:
		return r.reply, r.err
	case <-ctx.Done():
		select {
		case r := <-out.ch:
			return r.reply, r.err
		default:
		}
		return Reply{}, cancel()
	case <-c.done:
		return c.lost(out)
	}
}

// lost is the end of a call that may have reached the peer when the
// connection ended, unless its answer arrived first.
func (c *Conn) lost(out *outgoing) (Reply, error) {
	<-c.done
	select {
	case r := <-out.ch:
		return r.reply, r.err
	default:
	}
	if errors.Is(c.err, ErrClosed) || errors.Is(c.err, ErrTransport) {
		return Reply{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, c.err)
	}
	return Reply{}, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, ErrTransport, c.err)
}

func validateCall(call Call) error {
	if err := validText("op", call.Op, maxOpLen); err != nil {
		return err
	}
	if call.Operation != "" {
		if err := ValidID(call.Operation); err != nil {
			return fmt.Errorf("operation: %w", err)
		}
	}
	if call.Run != nil {
		if err := call.Run.validate(); err != nil {
			return err
		}
	}
	if len(call.Args) > 0 && !json.Valid(call.Args) {
		return errors.New("args are not JSON")
	}
	return nil
}

// SendEvents queues a batch of a run generation's events to be sent, in the
// order SendEvents calls queue them. It waits while Limits.EventWindow batches
// are unacknowledged, not for the write: the peer's Ack confirms delivery. A
// batch must continue the previous one of its run generation on this
// connection without a gap. A batch refused here, for its size or sequence,
// changes nothing: the same seq may be sent again.
func (c *Conn) SendEvents(ctx context.Context, b Batch) error {
	if err := b.validate(c.limits.MaxBatch); err != nil {
		return fmt.Errorf("invalid batch: %w", err)
	}
	raw, err := c.encode(TypeEvents, "", b)
	if err != nil {
		return fmt.Errorf("invalid batch: %w", err)
	}
	follows := func() error {
		if last, ok := c.sendLast[b.Run]; ok && b.Events[0].Seq != last+1 {
			return fmt.Errorf("invalid batch: seq %d does not follow %d", b.Events[0].Seq, last)
		}
		return nil
	}
	// Checked before waiting for the window, and again once it is open.
	c.mu.Lock()
	err = follows()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case c.window <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.closedErr()
	}
	c.mu.Lock()
	err = follows()
	queued := false
	if err == nil {
		// The sequence is committed as the frame is queued, in one step, so
		// that it matches the order on the wire.
		if queued = c.enqueue(&frame{raw: raw}); queued {
			last := b.Events[len(b.Events)-1].Seq
			c.sendLast[b.Run] = last
			c.sent = append(c.sent, batchMark{b.Run, last, b.Cursor})
		}
	}
	c.mu.Unlock()
	if queued {
		return nil
	}
	<-c.window
	if err != nil {
		return err
	}
	return c.endedErr()
}

// Ack tells the peer that a run generation's events up to a.Seq are stored.
// a.Seq and a.Cursor must be the last seq and the cursor of a batch received
// and not yet acknowledged; the ack releases it and every earlier batch of its
// run generation. An ack inside a batch, a repeat, or one with another cursor
// is refused and changes nothing. Ack does not wait for the write; an ack not
// yet written is replaced by a later one of the same run generation.
func (c *Conn) Ack(a Ack) error {
	if err := a.Run.validate(); err != nil {
		return fmt.Errorf("invalid ack: %w", err)
	}
	if err := validText("cursor", a.Cursor, maxCursorLen); err != nil {
		return fmt.Errorf("invalid ack: %w", err)
	}
	c.mu.Lock()
	if c.isDone() || c.leaving != nil {
		c.mu.Unlock()
		return c.endedErr()
	}
	defer c.mu.Unlock()
	if err := acknowledges(c.received, a); err != nil {
		return fmt.Errorf("invalid ack: %w", err)
	}
	var n int
	c.received, n = release(c.received, a.Run, a.Seq, nil)
	// Entries stay bounded: each holds at least one batch of the window.
	p := c.acks[a.Run]
	c.acks[a.Run] = pendingAck{ack: a, batches: p.batches + n}
	c.ackHeld += n
	c.poke()
	return nil
}

// NextAck waits for the peer's next acknowledgement of a batch sent here. One
// not yet taken is replaced by a later one of its run generation, which covers
// it, so they never pile up. Those received before the connection ended are
// still returned. Only one goroutine may call it at a time.
func (c *Conn) NextAck(ctx context.Context) (Ack, error) {
	for {
		// Looked at first: an ack recorded before the end is then seen below.
		ended := c.isDone()
		c.mu.Lock()
		for run, a := range c.acked {
			delete(c.acked, run)
			c.mu.Unlock()
			return a, nil
		}
		c.mu.Unlock()
		if ended {
			return Ack{}, c.closedErr()
		}
		select {
		case <-c.ackWake:
		case <-c.done:
		case <-ctx.Done():
			return Ack{}, ctx.Err()
		}
	}
}

// acknowledges checks that a names the end of an unacknowledged batch, with
// that batch's cursor.
func acknowledges(marks []batchMark, a Ack) error {
	i := slices.IndexFunc(marks, func(m batchMark) bool { return m.run == a.Run && m.last == a.Seq })
	if i < 0 {
		return fmt.Errorf("seq %d does not end an unacknowledged batch", a.Seq)
	}
	if marks[i].cursor != a.Cursor {
		return fmt.Errorf("cursor is not that of the batch ending at seq %d", a.Seq)
	}
	return nil
}

// release drops the marks of run up to seq, taking a window token for each,
// and says how many it dropped.
func release(marks []batchMark, run RunRef, seq uint64, window chan struct{}) ([]batchMark, int) {
	n := 0
	marks = slices.DeleteFunc(marks, func(m batchMark) bool {
		if m.run != run || m.last > seq {
			return false
		}
		if window != nil {
			<-window
		}
		n++
		return true
	})
	return marks, n
}

func (c *Conn) readLoop() {
	defer close(c.events)
	for {
		body, err := c.r.Read()
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				c.shutdown(fmt.Errorf("%w: the peer closed the stream", ErrTransport))
			case errors.Is(err, ErrMalformed):
				c.fail(err)
			default:
				c.shutdown(err)
			}
			return
		}
		var m Message
		if err := json.Unmarshal(body, &m); err != nil {
			c.fail(fmt.Errorf("%w: frame is not a message: %v", ErrMalformed, err))
			return
		}
		if m.Type == TypeGoodbye {
			c.shutdown(goodbyeErr(m))
			return
		}
		if err := c.dispatch(m); err != nil {
			if errors.Is(err, ErrMalformed) {
				c.fail(err)
			} else {
				c.shutdown(err)
			}
			return
		}
	}
}

func (c *Conn) dispatch(m Message) error {
	switch m.Type {
	case TypeReply, TypeError:
		return c.answered(m)
	case TypeCall:
		return c.serve(m)
	case TypeCancel:
		c.mu.Lock()
		if s, ok := c.served[m.ID]; ok && s.cancel != nil {
			s.cancel()
		}
		c.mu.Unlock()
		return nil
	case TypeEvents:
		return c.receive(m)
	case TypeAck:
		var a Ack
		if err := decodeBody(m, &a); err != nil {
			return err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := acknowledges(c.sent, a); err != nil {
			return fmt.Errorf("%w: ack: %v", ErrMalformed, err)
		}
		c.sent, _ = release(c.sent, a.Run, a.Seq, c.window)
		c.acked[a.Run] = a
		select {
		case c.ackWake <- struct{}{}:
		default:
		}
		return nil
	}
	return fmt.Errorf("%w: unexpected message %q", ErrMalformed, clip(string(m.Type), maxCodeLen))
}

// goodbyeErr is why the peer said it ended the connection. Its finding our
// input malformed is reported as ErrMalformed, anything else as ErrTransport.
func goodbyeErr(m Message) error {
	var g Goodbye
	if decodeBody(m, &g) != nil {
		return fmt.Errorf("%w: the peer ended the connection", ErrTransport)
	}
	reason := clip(g.Code, maxCodeLen)
	if g.Message != "" {
		reason += ": " + clip(g.Message, maxMessageLen)
	}
	if g.Code == CodeMalformed {
		return fmt.Errorf("%w: the peer refused our input: %s", ErrMalformed, reason)
	}
	return fmt.Errorf("%w: the peer ended the connection: %s", ErrTransport, reason)
}

func (c *Conn) answered(m Message) error {
	c.mu.Lock()
	out, ok := c.calls[m.ID]
	delete(c.calls, m.ID)
	c.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: answer to unknown call %q", ErrMalformed, clip(m.ID, MaxIDLen))
	}
	var r result
	if m.Type == TypeReply {
		if err := decodeBody(m, &r.reply); err != nil {
			return err
		}
	} else {
		e := new(Error)
		if err := decodeBody(m, e); err != nil {
			return err
		}
		if err := e.validate(); err != nil {
			return fmt.Errorf("%w: %v", ErrMalformed, err)
		}
		r.err = e
	}
	out.ch <- r
	<-c.slots
	return nil
}

// serve starts a peer's call, or queues its refusal. Each holds its call ID,
// and counts against the call limit, until the writer takes its answer. A
// peer that keeps sending calls past twice the limit, while answers wait to
// be written, is not keeping to the limit and is cut off.
func (c *Conn) serve(m Message) error {
	if err := ValidID(m.ID); err != nil {
		return fmt.Errorf("%w: call ID: %v", ErrMalformed, err)
	}
	c.mu.Lock()
	_, dup := c.served[m.ID]
	n := len(c.served)
	c.mu.Unlock()
	switch {
	case dup:
		return fmt.Errorf("%w: duplicate call ID %q", ErrMalformed, m.ID)
	case n >= 2*c.limits.MaxCalls:
		return fmt.Errorf("%w: more than %d calls unanswered", ErrMalformed, 2*c.limits.MaxCalls)
	}
	refuse := func(code string, outcome Outcome, msg string) error {
		raw, err := c.encode(TypeError, m.ID, Error{Code: code, Outcome: outcome, Message: clip(msg, maxMessageLen)})
		if err != nil {
			return err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.answer(m.ID, &served{}, "", raw)
		return nil
	}
	if n >= c.limits.MaxCalls {
		return refuse(CodeBusy, NotApplied, "too many calls in flight")
	}
	var call Call
	if err := decodeBody(m, &call); err != nil {
		return refuse(CodeInvalidArgs, NotApplied, err.Error())
	}
	if err := validateCall(call); err != nil {
		return refuse(CodeInvalidArgs, NotApplied, err.Error())
	}
	if c.handler == nil {
		return refuse(CodeUnsupportedOp, NotApplied, "this side serves no calls")
	}
	c.mu.Lock()
	pending := call.Operation != "" && c.ops[call.Operation]
	c.mu.Unlock()
	if pending {
		return refuse(CodeOperationPending, StillPending, "the operation is already in progress")
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	if c.isDone() {
		c.mu.Unlock()
		cancel()
		return nil
	}
	c.served[m.ID] = &served{cancel: cancel}
	if call.Operation != "" {
		c.ops[call.Operation] = true
	}
	c.mu.Unlock()
	go c.run(ctx, cancel, m.ID, call)
	return nil
}

// answer queues the frame that answers served call id, which, with its
// operation, stays reserved until the writer takes the frame. Call with c.mu
// held.
func (c *Conn) answer(id string, s *served, operation string, raw []byte) {
	c.served[id] = s
	release := func() {
		delete(c.served, id)
		if operation != "" {
			delete(c.ops, operation)
		}
	}
	if !c.enqueue(&frame{raw: raw, onTake: release}) {
		release()
	}
}

func (c *Conn) run(ctx context.Context, cancel context.CancelFunc, id string, call Call) {
	reply, err := c.handler.ServeCall(ctx, call)
	var e *Error
	switch {
	case err == nil:
	case errors.As(err, &e):
		if e.validate() != nil {
			e = &Error{Code: CodeFailed, Outcome: Unknown, Message: "the handler returned an invalid error"}
		}
	case ctx.Err() != nil:
		e = &Error{Code: CodeCancelled, Outcome: Unknown, Message: clip(err.Error(), maxMessageLen)}
	default:
		e = &Error{Code: CodeFailed, Outcome: Unknown, Message: clip(err.Error(), maxMessageLen)}
	}
	cancel()
	var raw []byte
	if e == nil {
		if len(reply.Result) > 0 && !json.Valid(reply.Result) {
			e = &Error{Code: CodeFailed, Outcome: Unknown, Message: "the handler returned a result that is not JSON"}
		} else if raw, err = c.encode(TypeReply, id, reply); errors.Is(err, ErrFrameTooLarge) {
			e = &Error{Code: CodeFailed, Outcome: Unknown, Message: "the result exceeds the frame limit"}
		} else if err != nil {
			e = &Error{Code: CodeFailed, Outcome: Unknown, Message: clip(err.Error(), maxMessageLen)}
		}
	}
	if e != nil {
		raw, err = c.encode(TypeError, id, e)
		if err != nil {
			// An error body is far smaller than the least frame limit.
			raw, _ = c.encode(TypeError, id, Error{Code: CodeFailed, Outcome: Unknown})
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The call keeps its ID and its place against the limit until the writer
	// takes the answer; the peer may reuse neither before it is answered.
	c.answer(id, c.served[id], call.Operation, raw)
	if e == nil && reply.Sent != nil {
		reply.Sent()
	}
}

func (c *Conn) receive(m Message) error {
	var b Batch
	if err := decodeBody(m, &b); err != nil {
		return err
	}
	if err := b.validate(c.limits.MaxBatch); err != nil {
		return fmt.Errorf("%w: batch: %v", ErrMalformed, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, ok := c.recvLast[b.Run]; ok && b.Events[0].Seq != last+1 {
		return fmt.Errorf("%w: batch seq %d does not follow %d", ErrMalformed, b.Events[0].Seq, last)
	}
	// Batches acknowledged by an ack not yet taken still fill the peer's
	// window, so they count here too.
	if len(c.received)+c.ackHeld >= c.limits.EventWindow {
		return fmt.Errorf("%w: more than %d unacknowledged batches", ErrMalformed, c.limits.EventWindow)
	}
	// The consumer owns b.Events once it is published and may change it at
	// once, so the endpoint is read before.
	last := b.Events[len(b.Events)-1].Seq
	select {
	case c.events <- b:
	default:
		return fmt.Errorf("%w: event queue is full", ErrMalformed)
	}
	c.recvLast[b.Run] = last
	c.received = append(c.received, batchMark{b.Run, last, b.Cursor})
	return nil
}

// writeMessage writes a message directly, as in the handshake, before the
// connection's writer starts.
func writeMessage(w *FrameWriter, typ Type, id string, body any) error {
	raw, err := encodeMessage(typ, id, body)
	if err != nil {
		return err
	}
	return w.Write(raw)
}

func encodeMessage(typ Type, id string, body any) ([]byte, error) {
	m := Message{Type: typ, ID: id}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", typ, err)
		}
		m.Body = raw
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", typ, err)
	}
	return raw, nil
}

func readMessage(r *FrameReader) (Message, error) {
	body, err := r.Read()
	if errors.Is(err, io.EOF) {
		return Message{}, fmt.Errorf("%w: the peer closed the stream", ErrTransport)
	}
	if err != nil {
		return Message{}, err
	}
	var m Message
	if err := json.Unmarshal(body, &m); err != nil {
		return Message{}, fmt.Errorf("%w: frame is not a message: %v", ErrMalformed, err)
	}
	return m, nil
}

func decodeBody(m Message, v any) error {
	if len(m.Body) == 0 {
		return fmt.Errorf("%w: %s without a body", ErrMalformed, m.Type)
	}
	if err := json.Unmarshal(m.Body, v); err != nil {
		return fmt.Errorf("%w: %s body: %v", ErrMalformed, m.Type, err)
	}
	return nil
}
