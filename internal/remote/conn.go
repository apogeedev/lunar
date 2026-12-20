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
	served map[string]context.CancelFunc
	ops    map[string]bool
	// sent and received are unacknowledged batches; sendLast and recvLast the
	// last seq sent and received of each run generation.
	sent     []batchMark
	received []batchMark
	sendLast map[RunRef]uint64
	recvLast map[RunRef]uint64

	// leaving is why this side is ending the connection, once it is.
	leaving error

	done    chan struct{}
	errOnce sync.Once
	err     error
}

type batchMark struct {
	run  RunRef
	last uint64
}

type outgoing struct {
	ch chan result
}

type result struct {
	reply Reply
	err   error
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
		served:   map[string]context.CancelFunc{},
		ops:      map[string]bool{},
		sendLast: map[RunRef]uint64{},
		recvLast: map[RunRef]uint64{},
		done:     make(chan struct{}),
	}
	go c.readLoop()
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
		for _, cancel := range c.served {
			cancel()
		}
		c.mu.Unlock()
		c.rw.Close()
	})
}

// fail ends the connection for a protocol violation, telling the peer why.
func (c *Conn) fail(err error) {
	c.leave(Goodbye{Code: CodeMalformed, Message: clip(err.Error(), maxMessageLen)}, err)
}

// leave says goodbye, waiting a moment for it to be written, and ends the
// connection with err.
func (c *Conn) leave(g Goodbye, err error) {
	select {
	case <-c.done:
		return
	default:
	}
	c.mu.Lock()
	if c.leaving == nil {
		c.leaving = err
	}
	c.mu.Unlock()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		writeMessage(c.w, TypeGoodbye, "", g)
	}()
	select {
	case <-sent:
	case <-time.After(goodbyeGrace):
	}
	c.shutdown(err)
}

func (c *Conn) send(typ Type, id string, body any) error {
	select {
	case <-c.done:
		return c.closedErr()
	default:
	}
	err := writeMessage(c.w, typ, id, body)
	if errors.Is(err, ErrTransport) {
		c.shutdown(err)
	}
	return err
}

func (c *Conn) closedErr() error {
	if errors.Is(c.err, ErrClosed) {
		return c.err
	}
	return fmt.Errorf("%w: %w", ErrClosed, c.err)
}

// Call performs call on the peer and waits for its answer. A Reply with
// Pending set was accepted and has not finished. A failure the peer reports is
// an *Error, whose Outcome says what it did. When ctx ends after the call was
// sent, a cancel is sent and the error wraps ErrOutcomeUnknown and ctx's error;
// when the transport fails first, ErrOutcomeUnknown and ErrTransport. Either
// way ask again by call.Operation. An error before sending, which wraps
// neither, means nothing reached the peer.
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
	out := &outgoing{ch: make(chan result, 1)}
	c.calls[id] = out
	c.mu.Unlock()

	if err := c.send(TypeCall, id, call); err != nil {
		c.mu.Lock()
		delete(c.calls, id)
		c.mu.Unlock()
		<-c.slots
		if errors.Is(err, ErrTransport) {
			return Reply{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
		}
		return Reply{}, err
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
		// The slot stays taken until the peer answers, as the call still
		// counts against its limit until then.
		c.send(TypeCancel, id, nil)
		return Reply{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, ctx.Err())
	case <-c.done:
		select {
		case r := <-out.ch:
			return r.reply, r.err
		default:
		}
		if errors.Is(c.err, ErrClosed) {
			return Reply{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, c.err)
		}
		return Reply{}, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, ErrTransport, c.err)
	}
}

func validateCall(call Call) error {
	if call.Op == "" || len(call.Op) > maxOpLen {
		return fmt.Errorf("op must be 1 to %d bytes", maxOpLen)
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

// SendEvents sends a batch of a run generation's events. It waits while
// Limits.EventWindow batches are unacknowledged. A batch must continue the
// previous one of its run generation on this connection without a gap.
func (c *Conn) SendEvents(ctx context.Context, b Batch) error {
	if err := b.validate(c.limits.MaxBatch); err != nil {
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
	err := follows()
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
	if err := follows(); err != nil {
		c.mu.Unlock()
		<-c.window
		return err
	}
	c.sendLast[b.Run] = b.Events[len(b.Events)-1].Seq
	c.sent = append(c.sent, batchMark{b.Run, b.Events[len(b.Events)-1].Seq})
	c.mu.Unlock()
	// The mark stays if the send fails: the connection is then over.
	return c.send(TypeEvents, "", b)
}

// Ack tells the peer that a run generation's events up to a.Seq, which must
// have been received, are stored.
func (c *Conn) Ack(a Ack) error {
	if err := a.Run.validate(); err != nil {
		return fmt.Errorf("invalid ack: %w", err)
	}
	if a.Cursor == "" || len(a.Cursor) > maxCursorLen {
		return fmt.Errorf("invalid ack: cursor must be 1 to %d bytes", maxCursorLen)
	}
	c.mu.Lock()
	if last, ok := c.recvLast[a.Run]; !ok || a.Seq > last || a.Seq == 0 {
		c.mu.Unlock()
		return fmt.Errorf("invalid ack: seq %d was not received", a.Seq)
	}
	c.received = release(c.received, a.Run, a.Seq, nil)
	c.mu.Unlock()
	return c.send(TypeAck, "", a)
}

// release drops the marks of run up to seq, taking a window token for each.
func release(marks []batchMark, run RunRef, seq uint64, window chan struct{}) []batchMark {
	return slices.DeleteFunc(marks, func(m batchMark) bool {
		if m.run != run || m.last > seq {
			return false
		}
		if window != nil {
			<-window
		}
		return true
	})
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
		if cancel, ok := c.served[m.ID]; ok {
			cancel()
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
		if last, ok := c.sendLast[a.Run]; !ok || a.Seq > last {
			return fmt.Errorf("%w: ack of seq %d that was not sent", ErrMalformed, a.Seq)
		}
		c.sent = release(c.sent, a.Run, a.Seq, c.window)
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

func (c *Conn) serve(m Message) error {
	if err := ValidID(m.ID); err != nil {
		return fmt.Errorf("%w: call ID: %v", ErrMalformed, err)
	}
	c.mu.Lock()
	_, dup := c.served[m.ID]
	busy := len(c.served) >= c.limits.MaxCalls
	c.mu.Unlock()
	if dup {
		return fmt.Errorf("%w: duplicate call ID %q", ErrMalformed, m.ID)
	}
	refuse := func(code string, outcome Outcome, msg string) error {
		err := c.send(TypeError, m.ID, Error{Code: code, Outcome: outcome, Message: msg})
		if errors.Is(err, ErrTransport) {
			return err
		}
		return nil
	}
	if busy {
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
	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	if call.Operation != "" && c.ops[call.Operation] {
		c.mu.Unlock()
		cancel()
		return refuse(CodeOperationPending, StillPending, "the operation is already in progress")
	}
	select {
	case <-c.done:
		c.mu.Unlock()
		cancel()
		return nil
	default:
	}
	c.served[m.ID] = cancel
	if call.Operation != "" {
		c.ops[call.Operation] = true
	}
	c.mu.Unlock()
	go c.run(ctx, cancel, m.ID, call)
	return nil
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
	// Free the call ID before answering: the peer may reuse it once answered.
	c.mu.Lock()
	delete(c.served, id)
	if call.Operation != "" {
		delete(c.ops, call.Operation)
	}
	c.mu.Unlock()
	cancel()
	if e == nil {
		if len(reply.Result) > 0 && !json.Valid(reply.Result) {
			e = &Error{Code: CodeFailed, Outcome: Unknown, Message: "the handler returned a result that is not JSON"}
		} else if err := c.send(TypeReply, id, reply); err == nil || !errors.Is(err, ErrFrameTooLarge) {
			return
		} else {
			e = &Error{Code: CodeFailed, Outcome: Unknown, Message: "the result exceeds the frame limit"}
		}
	}
	c.send(TypeError, id, e)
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
	if len(c.received) >= c.limits.EventWindow {
		return fmt.Errorf("%w: more than %d unacknowledged batches", ErrMalformed, c.limits.EventWindow)
	}
	select {
	case c.events <- b:
	default:
		return fmt.Errorf("%w: event queue is full", ErrMalformed)
	}
	c.recvLast[b.Run] = b.Events[len(b.Events)-1].Seq
	c.received = append(c.received, batchMark{b.Run, b.Events[len(b.Events)-1].Seq})
	return nil
}

func writeMessage(w *FrameWriter, typ Type, id string, body any) error {
	m := Message{Type: typ, ID: id}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode %s: %w", typ, err)
		}
		m.Body = raw
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode %s: %w", typ, err)
	}
	return w.Write(raw)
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
