package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	maxConcurrentBrokerRequests = 16
	brokerBusyQueueSize         = 64
)

type brokerBusyReply struct {
	reqID      string
	handshaked bool
	bound      FencingHeader
}

var (
	// ErrClientClosed indicates the IPC client has been closed or its read loop exited.
	ErrClientClosed = errors.New("worker client: closed")
	// ErrNotHandshaked indicates an operation requiring a completed hello/ready handshake was called early.
	ErrNotHandshaked = errors.New("worker client: handshake not completed")
	// ErrAlreadyHandshaked indicates Handshake was called more than once on the same client.
	ErrAlreadyHandshaked = errors.New("worker client: handshake already completed")
)

// ProtocolError represents a structured MsgError frame returned by the worker.
type ProtocolError struct {
	Code    string
	Message string
	Fatal   bool
}

func (e *ProtocolError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("worker error [%s] (fatal=%v): %s", e.Code, e.Fatal, e.Message)
}

// ClientConfig configures a parent-side typed NDJSON IPC client.
type ClientConfig struct {
	Reader          io.ReadCloser
	Writer          io.WriteCloser
	ExpectedPID     int
	ParentBootNonce string
}

// Client manages typed NDJSON IPC with a single worker subprocess.
// A background read loop dispatches inbound frames by request_id to avoid
// head-of-line blocking and wakes all pending waiters on EOF or error.
type Client struct {
	r               io.ReadCloser
	w               io.WriteCloser
	fr              *FrameReader
	fw              *FrameWriter
	expectedPID     int
	parentBootNonce string

	reqSeq atomic.Uint64

	mu               sync.Mutex
	handshakeDone    bool
	handshakeReqID   string
	handshakeFencing FencingHeader
	boundFencing     FencingHeader
	brokerHandler    BrokerHandler
	pending          map[string]chan Envelope
	closed           bool
	termErr          error

	done         chan struct{}
	closeOnce    sync.Once
	readDone     chan struct{}
	brokerCtx    context.Context
	brokerCancel context.CancelFunc
	brokerSem    chan struct{}
	busyCh       chan brokerBusyReply
	brokerWG     sync.WaitGroup
}

// NewClient creates a Client and starts its background inbound frame dispatcher.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Reader == nil {
		return nil, errors.New("worker client: reader is required")
	}
	if cfg.Writer == nil {
		return nil, errors.New("worker client: writer is required")
	}
	nonce := strings.TrimSpace(cfg.ParentBootNonce)
	if nonce == "" {
		generated, err := NewBootNonce()
		if err != nil {
			return nil, err
		}
		nonce = generated
	}
	brokerCtx, brokerCancel := context.WithCancel(context.Background())
	c := &Client{
		r:               cfg.Reader,
		w:               cfg.Writer,
		fr:              NewFrameReader(cfg.Reader),
		fw:              NewFrameWriter(cfg.Writer),
		expectedPID:     cfg.ExpectedPID,
		parentBootNonce: nonce,
		pending:         make(map[string]chan Envelope),
		done:            make(chan struct{}),
		readDone:        make(chan struct{}),
		brokerCtx:       brokerCtx,
		brokerCancel:    brokerCancel,
		brokerSem:       make(chan struct{}, maxConcurrentBrokerRequests),
		busyCh:          make(chan brokerBusyReply, brokerBusyQueueSize),
	}
	go c.readLoop()
	c.brokerWG.Add(1)
	go c.brokerBusyLoop()
	return c, nil
}

// ParentBootNonce returns the parent boot nonce bound to this client session.
func (c *Client) ParentBootNonce() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.parentBootNonce
}

// SetBrokerHandler registers the handler for inbound MsgBrokerRequest frames
// sent by the worker subprocess. Pass nil to clear.
func (c *Client) SetBrokerHandler(h BrokerHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.brokerHandler = h
}

// BoundFencing returns the fencing header agreed upon during Handshake.
func (c *Client) BoundFencing() (FencingHeader, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boundFencing, c.handshakeDone
}

// Done returns a channel closed when the read loop exits and all waiters are released.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Err returns the terminal error that ended the client session, or nil if still active.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.termErr
}

// Close closes the underlying streams, terminates the read loop, cancels
// in-flight broker handlers, and waits for all active workers to exit.
func (c *Client) Close() error {
	c.terminate(ErrClientClosed)
	<-c.readDone
	c.brokerCancel()
	c.brokerWG.Wait()
	return nil
}

func (c *Client) closeStreams() {
	c.closeOnce.Do(func() {
		_ = c.w.Close()
		_ = c.r.Close()
	})
}

func (c *Client) terminate(err error) {
	if err == nil {
		err = ErrClientClosed
	}
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.termErr = err
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		close(c.done)
	}
	c.mu.Unlock()
	c.closeStreams()
}

func (c *Client) readLoop() {
	defer func() {
		c.brokerCancel()
		close(c.readDone)
	}()

	for {
		env, err := c.fr.ReadEnvelope()
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.terminate(fmt.Errorf("%w: %v", ErrClientClosed, io.EOF))
			} else {
				c.terminate(err)
			}
			return
		}

		// Enforce fencing consistency on every post-handshake frame carrying FencingHeader.
		c.mu.Lock()
		handshaked := c.handshakeDone
		hsReqID := c.handshakeReqID
		hsFencing := c.handshakeFencing
		bound := c.boundFencing
		brokerFn := c.brokerHandler
		ch := c.pending[env.RequestID]
		if ch != nil {
			delete(c.pending, env.RequestID)
		}
		c.mu.Unlock()

		// Synchronously validate and commit handshake state on the matching response
		// before looping to read the next frame, preventing any race between
		// Handshake() binding boundFencing and readLoop() dispatching subsequent frames.
		if !handshaked && hsReqID != "" && env.RequestID == hsReqID {
			if env.Type == MsgReady {
				if err := c.validateAndCommitReady(env, hsFencing); err != nil {
					c.terminate(err)
					if ch != nil {
						close(ch)
					}
					return
				}
				if ch != nil {
					ch <- env
					close(ch)
				}
				continue
			}
			c.mu.Lock()
			if c.handshakeReqID == hsReqID {
				c.handshakeReqID = ""
			}
			c.mu.Unlock()
		}

		if handshaked && env.Fencing != nil {
			if err := env.Fencing.MatchesAssignment(bound); err != nil {
				c.terminate(err)
				if ch != nil {
					close(ch)
				}
				return
			}
			if env.Fencing.PID != bound.PID || env.Fencing.BootNonce != bound.BootNonce {
				c.terminate(fmt.Errorf("%w: pid/boot_nonce mismatch", ErrFencingMismatch))
				if ch != nil {
					close(ch)
				}
				return
			}
		}

		if env.Type == MsgBrokerRequest {
			select {
			case c.brokerSem <- struct{}{}:
				c.brokerWG.Add(1)
				go func() {
					defer c.brokerWG.Done()
					defer func() { <-c.brokerSem }()
					c.handleBrokerRequest(env, handshaked, bound, brokerFn)
				}()
			default:
				// Enqueue broker_busy off readLoop into a bounded FIFO queue so
				// bursts are delivered without dropping on healthy pipes, while
				// a full stdin pipe can never stall readLoop from reading
				// MsgShutdownAck, MsgResult, or EOF.
				select {
				case c.busyCh <- brokerBusyReply{reqID: env.RequestID, handshaked: handshaked, bound: bound}:
				default:
				}
			}
			continue
		}

		if env.Type == MsgError {
			p, decErr := env.DecodePayload()
			if decErr == nil {
				if ep, ok := p.(ErrorPayload); ok && ep.Fatal {
					if ch != nil {
						ch <- env
						close(ch)
					}
					c.terminate(&ProtocolError{Code: ep.Code, Message: ep.Message, Fatal: true})
					return
				}
			}
		}

		if ch != nil {
			ch <- env
			close(ch)
		}
	}
}

func (c *Client) brokerBusyLoop() {
	defer c.brokerWG.Done()
	for {
		select {
		case <-c.done:
			return
		case msg := <-c.busyCh:
			c.sendBrokerResponse(msg.reqID, msg.handshaked, msg.bound, BrokerResponsePayload{
				OK:        false,
				ErrorCode: "broker_busy",
				Error:     "too many concurrent broker requests",
			})
		}
	}
}

func (c *Client) handleBrokerRequest(env Envelope, handshaked bool, bound FencingHeader, handler BrokerHandler) {
	var resp BrokerResponsePayload
	switch {
	case !handshaked:
		resp = BrokerResponsePayload{
			OK:        false,
			ErrorCode: "handshake_required",
			Error:     "broker request received before handshake",
		}
	case env.Fencing == nil:
		resp = BrokerResponsePayload{
			OK:        false,
			ErrorCode: "invalid_fencing",
			Error:     "broker request missing fencing header",
		}
	case handler == nil:
		resp = BrokerResponsePayload{
			OK:        false,
			ErrorCode: "broker_unconfigured",
			Error:     "no broker handler configured on parent client",
		}
	default:
		p, err := env.DecodePayload()
		if err != nil {
			resp = BrokerResponsePayload{
				OK:        false,
				ErrorCode: "malformed_message",
				Error:     err.Error(),
			}
		} else {
			req := p.(BrokerRequestPayload)
			resp = handler(c.brokerCtx, bound, req)
		}
	}

	c.sendBrokerResponse(env.RequestID, handshaked, bound, resp)
}

func (c *Client) sendBrokerResponse(reqID string, handshaked bool, bound FencingHeader, resp BrokerResponsePayload) {
	if !handshaked {
		return
	}
	f := bound
	respEnv, err := NewEnvelope(MsgBrokerResponse, reqID, 0, &f, resp)
	if err != nil {
		return
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return
	}
	if _, err := c.fw.WriteEnvelope(respEnv); err != nil {
		c.terminate(err)
	}
}

func (c *Client) nextRequestID(prefix string) string {
	n := c.reqSeq.Add(1)
	return fmt.Sprintf("%s-%d", prefix, n)
}

func (c *Client) sendAndWait(ctx context.Context, env Envelope) (Envelope, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	ch := make(chan Envelope, 1)
	c.mu.Lock()
	if c.closed {
		err := c.termErr
		c.mu.Unlock()
		if err == nil {
			err = ErrClientClosed
		}
		return Envelope{}, err
	}
	if _, dup := c.pending[env.RequestID]; dup {
		c.mu.Unlock()
		return Envelope{}, fmt.Errorf("%w: duplicate active request_id %q", ErrInvalidRequestID, env.RequestID)
	}
	c.pending[env.RequestID] = ch
	c.mu.Unlock()

	if _, err := c.fw.WriteEnvelope(env); err != nil {
		c.mu.Lock()
		delete(c.pending, env.RequestID)
		c.mu.Unlock()
		c.terminate(err)
		return Envelope{}, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			if err := c.Err(); err != nil {
				return Envelope{}, err
			}
			return Envelope{}, ErrClientClosed
		}
		return resp, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, env.RequestID)
		c.mu.Unlock()
		return Envelope{}, ctx.Err()
	}
}

func (c *Client) validateAndCommitReady(resp Envelope, sentFencing FencingHeader) error {
	if resp.Fencing == nil {
		return fmt.Errorf("%w: ready missing fencing header", ErrInvalidFencing)
	}
	if err := resp.Fencing.MatchesAssignment(sentFencing); err != nil {
		return err
	}
	if c.expectedPID > 0 && resp.Fencing.PID != c.expectedPID {
		return fmt.Errorf("%w: ready pid %d != expected %d", ErrFencingMismatch, resp.Fencing.PID, c.expectedPID)
	}
	if strings.TrimSpace(resp.Fencing.BootNonce) == "" {
		return fmt.Errorf("%w: ready boot_nonce is required", ErrInvalidFencing)
	}
	if _, err := resp.DecodePayload(); err != nil {
		return err
	}
	c.mu.Lock()
	c.handshakeDone = true
	c.handshakeReqID = ""
	c.boundFencing = *resp.Fencing
	c.mu.Unlock()
	return nil
}

// Handshake sends MsgHello, waits for MsgReady, validates the worker's fencing
// response (including expected PID and non-empty BootNonce), and binds the session.
func (c *Client) Handshake(ctx context.Context, fencing FencingHeader, hello HelloPayload) (FencingHeader, ReadyPayload, error) {
	if fencing.PID <= 0 {
		fencing.PID = os.Getpid()
	}
	reqID := c.nextRequestID("hello")

	c.mu.Lock()
	if c.handshakeDone || c.handshakeReqID != "" {
		c.mu.Unlock()
		return FencingHeader{}, ReadyPayload{}, ErrAlreadyHandshaked
	}
	if fencing.ParentBootNonce == "" {
		fencing.ParentBootNonce = c.parentBootNonce
	} else {
		fencing.ParentBootNonce = strings.TrimSpace(fencing.ParentBootNonce)
		if fencing.ParentBootNonce == "" {
			fencing.ParentBootNonce = c.parentBootNonce
		} else {
			c.parentBootNonce = fencing.ParentBootNonce
		}
	}
	if strings.TrimSpace(fencing.BootNonce) == "" {
		// Hello requires a non-empty boot_nonce; the worker replaces it with its own on Ready.
		fencing.BootNonce = c.parentBootNonce
	}
	c.handshakeReqID = reqID
	c.handshakeFencing = fencing
	c.mu.Unlock()

	clearHandshake := func() {
		c.mu.Lock()
		if !c.handshakeDone && c.handshakeReqID == reqID {
			c.handshakeReqID = ""
		}
		c.mu.Unlock()
	}

	env, err := NewEnvelope(MsgHello, reqID, 0, &fencing, hello)
	if err != nil {
		clearHandshake()
		return FencingHeader{}, ReadyPayload{}, err
	}

	resp, err := c.sendAndWait(ctx, env)
	if err != nil {
		clearHandshake()
		return FencingHeader{}, ReadyPayload{}, err
	}
	if resp.Type == MsgError {
		clearHandshake()
		return FencingHeader{}, ReadyPayload{}, decodeProtocolError(resp)
	}
	if resp.Type != MsgReady {
		clearHandshake()
		err := fmt.Errorf("%w: expected ready, got %q", ErrMalformedMessage, resp.Type)
		c.terminate(err)
		return FencingHeader{}, ReadyPayload{}, err
	}

	p, err := resp.DecodePayload()
	if err != nil {
		c.terminate(err)
		return FencingHeader{}, ReadyPayload{}, err
	}
	ready := p.(ReadyPayload)

	bound, ok := c.BoundFencing()
	if !ok {
		return FencingHeader{}, ReadyPayload{}, ErrClientClosed
	}
	return bound, ready, nil
}

// Ping sends a liveness ping and waits for the matching MsgPong.
func (c *Client) Ping(ctx context.Context, timestampUnix int64) (PongPayload, error) {
	fencing, ok := c.BoundFencing()
	if !ok {
		return PongPayload{}, ErrNotHandshaked
	}
	reqID := c.nextRequestID("ping")
	env, err := NewEnvelope(MsgPing, reqID, 0, &fencing, PingPayload{TimestampUnix: timestampUnix})
	if err != nil {
		return PongPayload{}, err
	}

	resp, err := c.sendAndWait(ctx, env)
	if err != nil {
		return PongPayload{}, err
	}
	if resp.Type == MsgError {
		return PongPayload{}, decodeProtocolError(resp)
	}
	if resp.Type != MsgPong {
		return PongPayload{}, fmt.Errorf("%w: expected pong, got %q", ErrMalformedMessage, resp.Type)
	}
	p, err := resp.DecodePayload()
	if err != nil {
		return PongPayload{}, err
	}
	return p.(PongPayload), nil
}

// Execute sends MsgExecute with a generated request ID and waits for the matching MsgResult.
func (c *Client) Execute(ctx context.Context, req ExecutePayload) (ResultPayload, error) {
	return c.ExecuteWithID(ctx, c.nextRequestID("exec"), req)
}

// ExecuteWithID sends MsgExecute with the caller-specified request ID and waits
// for the matching MsgResult. Callers can pass reqID to Cancel if needed.
func (c *Client) ExecuteWithID(ctx context.Context, reqID string, req ExecutePayload) (ResultPayload, error) {
	fencing, ok := c.BoundFencing()
	if !ok {
		return ResultPayload{}, ErrNotHandshaked
	}
	env, err := NewEnvelope(MsgExecute, reqID, 0, &fencing, req)
	if err != nil {
		return ResultPayload{}, err
	}

	resp, err := c.sendAndWait(ctx, env)
	if err != nil {
		return ResultPayload{}, err
	}
	if resp.Type == MsgError {
		return ResultPayload{}, decodeProtocolError(resp)
	}
	if resp.Type != MsgResult {
		return ResultPayload{}, fmt.Errorf("%w: expected result, got %q", ErrMalformedMessage, resp.Type)
	}
	p, err := resp.DecodePayload()
	if err != nil {
		return ResultPayload{}, err
	}
	return p.(ResultPayload), nil
}

// Cancel sends a MsgCancel targeting targetReqID. The v1 protocol does not
// emit a separate cancel_ack; the caller observes the target Execute's MsgResult.
func (c *Client) Cancel(ctx context.Context, targetReqID, reason string) error {
	fencing, ok := c.BoundFencing()
	if !ok {
		return ErrNotHandshaked
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	env, err := NewEnvelope(MsgCancel, c.nextRequestID("cancel"), 0, &fencing, CancelPayload{
		TargetRequestID: targetReqID,
		Reason:          reason,
	})
	if err != nil {
		return err
	}
	c.mu.Lock()
	closed := c.closed
	termErr := c.termErr
	c.mu.Unlock()
	if closed {
		if termErr != nil {
			return termErr
		}
		return ErrClientClosed
	}
	if _, err := c.fw.WriteEnvelope(env); err != nil {
		c.terminate(err)
		return err
	}
	return nil
}

// Shutdown sends MsgShutdown and waits for MsgShutdownAck.
func (c *Client) Shutdown(ctx context.Context, reason string) (ShutdownAckPayload, error) {
	var fencingPtr *FencingHeader
	if fencing, ok := c.BoundFencing(); ok {
		f := fencing
		fencingPtr = &f
	}
	env, err := NewEnvelope(MsgShutdown, c.nextRequestID("shutdown"), 0, fencingPtr, ShutdownPayload{Reason: reason})
	if err != nil {
		return ShutdownAckPayload{}, err
	}

	resp, err := c.sendAndWait(ctx, env)
	if err != nil {
		return ShutdownAckPayload{}, err
	}
	if resp.Type == MsgError {
		return ShutdownAckPayload{}, decodeProtocolError(resp)
	}
	if resp.Type != MsgShutdownAck {
		return ShutdownAckPayload{}, fmt.Errorf("%w: expected shutdown_ack, got %q", ErrMalformedMessage, resp.Type)
	}
	p, err := resp.DecodePayload()
	if err != nil {
		return ShutdownAckPayload{}, err
	}
	return p.(ShutdownAckPayload), nil
}

func decodeProtocolError(env Envelope) error {
	p, err := env.DecodePayload()
	if err != nil {
		return fmt.Errorf("%w: decode error payload: %v", ErrMalformedMessage, err)
	}
	ep := p.(ErrorPayload)
	return &ProtocolError{
		Code:    ep.Code,
		Message: ep.Message,
		Fatal:   ep.Fatal,
	}
}
