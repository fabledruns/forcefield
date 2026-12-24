package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// ExecuteHandler runs a single ExecutePayload under the bound fencing context.
type ExecuteHandler func(ctx context.Context, fencing FencingHeader, req ExecutePayload) ResultPayload

// StdioConfig configures the standalone stdio worker loop.
type StdioConfig struct {
	Stdin              io.Reader
	Stdout             io.Writer
	Stderr             io.Writer
	PID                int
	BootNonce          string
	Handler            ExecuteHandler
	CloseStdinOnCancel bool
	ShutdownGrace      time.Duration
}

// NewBootNonce generates a random 128-bit hex boot nonce.
func NewBootNonce() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate boot nonce: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// RunStdio runs the typed NDJSON worker loop over stdin/stdout until clean
// shutdown, EOF, or protocol error. Diagnostics are written only to Stderr;
// Stdout is reserved exclusively for protocol frames.
func RunStdio(ctx context.Context, cfg StdioConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Stdin == nil {
		return errors.New("worker stdio: stdin is required")
	}
	if cfg.Stdout == nil {
		return errors.New("worker stdio: stdout is required")
	}
	if cfg.Stderr == nil {
		cfg.Stderr = io.Discard
	}
	if cfg.PID <= 0 {
		cfg.PID = os.Getpid()
	}
	if cfg.BootNonce == "" {
		nonce, err := NewBootNonce()
		if err != nil {
			return err
		}
		cfg.BootNonce = nonce
	}
	if cfg.Handler == nil {
		cfg.Handler = defaultExecuteHandler
	}
	shutdownGrace := cfg.ShutdownGrace
	if shutdownGrace <= 0 {
		shutdownGrace = DefaultShutdownGrace
	}

	reader := NewFrameReader(cfg.Stdin)
	writer := NewFrameWriter(cfg.Stdout)

	stopCancelWatch := context.AfterFunc(ctx, func() {
		if dl, ok := cfg.Stdin.(interface{ SetReadDeadline(time.Time) error }); ok {
			if err := dl.SetReadDeadline(time.Now()); err == nil {
				return
			}
		}
		if cfg.CloseStdinOnCancel {
			if c, ok := cfg.Stdin.(io.Closer); ok {
				_ = c.Close()
			}
		}
	})
	defer stopCancelWatch()

	var (
		helloReceived bool
		boundFencing  FencingHeader
		shuttingDown  bool

		execMu       sync.Mutex
		activeReqID  string
		activeCancel context.CancelFunc
		execWG       sync.WaitGroup

		brokerMu      sync.Mutex
		brokerSeq     atomic.Uint64
		brokerPending map[string]chan Envelope
		brokerClosed  bool
	)
	brokerPending = make(map[string]chan Envelope)

	closeBrokerWaiters := func() {
		brokerMu.Lock()
		if !brokerClosed {
			brokerClosed = true
			for id, ch := range brokerPending {
				close(ch)
				delete(brokerPending, id)
			}
		}
		brokerMu.Unlock()
	}
	defer closeBrokerWaiters()

	cancelActive := func() {
		execMu.Lock()
		cancel := activeCancel
		execMu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	waitActive := func() {
		cancelActive()
		closeBrokerWaiters()
		execWG.Wait()
	}
	defer func() {
		if !shuttingDown {
			waitActive()
		}
	}()

	sendError := func(reqID, code, msg string, fatal bool) {
		if reqID == "" {
			reqID = "protocol-error"
		}
		var fencingPtr *FencingHeader
		if helloReceived {
			f := boundFencing
			fencingPtr = &f
		}
		env, err := NewEnvelope(MsgError, reqID, 0, fencingPtr, ErrorPayload{
			Code:    code,
			Message: msg,
			Fatal:   fatal,
		})
		if err != nil {
			return
		}
		_, _ = writer.WriteEnvelope(env)
	}
	checkOptionalFencing := func(env Envelope) error {
		if !helloReceived || env.Fencing == nil {
			return nil
		}
		if err := env.Fencing.MatchesAssignment(boundFencing); err != nil {
			fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
			sendError(env.RequestID, "fencing_mismatch", err.Error(), true)
			return err
		}
		if env.Fencing.PID != boundFencing.PID || env.Fencing.BootNonce != boundFencing.BootNonce {
			err := fmt.Errorf("%w: pid/boot_nonce mismatch", ErrFencingMismatch)
			fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
			sendError(env.RequestID, "fencing_mismatch", err.Error(), true)
			return err
		}
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		env, payload, err := reader.ReadEnvelopeDecoded()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			fmt.Fprintf(cfg.Stderr, "worker: protocol read error: %v\n", err)
			sendError("protocol-error", errorCodeFor(err), err.Error(), true)
			return err
		}

		switch env.Type {
		case MsgHello:
			if helloReceived {
				err := fmt.Errorf("%w: duplicate hello", ErrMalformedMessage)
				fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
				sendError(env.RequestID, "unexpected_hello", err.Error(), true)
				return err
			}
			helloReceived = true
			boundFencing = *env.Fencing
			boundFencing.PID = cfg.PID
			boundFencing.BootNonce = cfg.BootNonce

			f := boundFencing
			readyEnv, err := NewEnvelope(MsgReady, env.RequestID, 0, &f, ReadyPayload{
				Capabilities: []string{"stdio-v1"},
			})
			if err != nil {
				return err
			}
			if _, err := writer.WriteEnvelope(readyEnv); err != nil {
				return err
			}

		case MsgShutdown:
			if err := checkOptionalFencing(env); err != nil {
				return err
			}
			p := payload.(ShutdownPayload)
			shuttingDown = true
			// Cancel the active execution so it begins unwinding and emits any
			// final broker RPCs (e.g. reconcile_usage, finish_run), while we
			// keep servicing MsgBrokerResponse frames until execution exits,
			// stdin EOF, ctx cancellation, or shutdown grace expires.
			cancelActive()

			execDone := make(chan struct{})
			go func() {
				execWG.Wait()
				close(execDone)
			}()

			shutdownComplete := false
			select {
			case <-execDone:
				shutdownComplete = true
			default:
			}

			if !shutdownComplete {
				type readItem struct {
					env     Envelope
					payload any
					err     error
				}
				inCh := make(chan readItem, 1)
				stopRead := make(chan struct{})
				go func() {
					for {
						rEnv, rPayload, rErr := reader.ReadEnvelopeDecoded()
						select {
						case inCh <- readItem{env: rEnv, payload: rPayload, err: rErr}:
						case <-stopRead:
							return
						}
						if rErr != nil {
							return
						}
					}
				}()

				graceTimer := time.NewTimer(shutdownGrace)
			drainLoop:
				for {
					select {
					case <-execDone:
						break drainLoop
					case <-ctx.Done():
						break drainLoop
					case <-graceTimer.C:
						break drainLoop
					case item := <-inCh:
						if item.err != nil {
							break drainLoop
						}
						switch item.env.Type {
						case MsgBrokerResponse:
							if !helloReceived {
								break drainLoop
							}
							if err := checkOptionalFencing(item.env); err != nil {
								graceTimer.Stop()
								close(stopRead)
								closeBrokerWaiters()
								return err
							}
							brokerMu.Lock()
							ch := brokerPending[item.env.RequestID]
							if ch != nil {
								delete(brokerPending, item.env.RequestID)
							}
							brokerMu.Unlock()
							if ch != nil {
								ch <- item.env
								close(ch)
							}
						case MsgExecute, MsgPing, MsgShutdown:
							sendError(item.env.RequestID, "shutting_down", "worker is shutting down", false)
						case MsgCancel:
							if err := checkOptionalFencing(item.env); err == nil {
								cancelActive()
							}
						}
					}
				}
				graceTimer.Stop()
				close(stopRead)
			}

			closeBrokerWaiters()
			var fencingPtr *FencingHeader
			if helloReceived {
				f := boundFencing
				fencingPtr = &f
			}
			ackEnv, err := NewEnvelope(MsgShutdownAck, env.RequestID, 0, fencingPtr, ShutdownAckPayload{
				Reason: p.Reason,
			})
			if err != nil {
				return err
			}
			_, err = writer.WriteEnvelope(ackEnv)
			return err

		case MsgPing:
			if !helloReceived {
				err := fmt.Errorf("%w: ping before hello", ErrMalformedMessage)
				fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
				sendError(env.RequestID, "handshake_required", err.Error(), true)
				return err
			}
			if err := checkOptionalFencing(env); err != nil {
				return err
			}
			p := payload.(PingPayload)
			f := boundFencing
			pongEnv, err := NewEnvelope(MsgPong, env.RequestID, 0, &f, PongPayload{
				TimestampUnix: p.TimestampUnix,
			})
			if err != nil {
				return err
			}
			if _, err := writer.WriteEnvelope(pongEnv); err != nil {
				return err
			}

		case MsgExecute:
			if !helloReceived {
				err := fmt.Errorf("%w: execute before hello", ErrMalformedMessage)
				fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
				sendError(env.RequestID, "handshake_required", err.Error(), true)
				return err
			}
			if err := checkOptionalFencing(env); err != nil {
				return err
			}
			p := payload.(ExecutePayload)

			execMu.Lock()
			if activeReqID != "" {
				execMu.Unlock()
				sendError(env.RequestID, "worker_busy", "another execution is already active", false)
				continue
			}
			execCtx, cancel := context.WithCancel(ctx)
			activeReqID = env.RequestID
			activeCancel = cancel
			execWG.Add(1)
			execMu.Unlock()

			reqID := env.RequestID
			fencing := boundFencing
			brokerCaller := &stdioBrokerCaller{
				writer:  writer,
				fencing: fencing,
				seq:     &brokerSeq,
				mu:      &brokerMu,
				pending: brokerPending,
				closed:  &brokerClosed,
			}
			execCtx = WithBrokerCaller(execCtx, brokerCaller)
			go func() {
				defer execWG.Done()
				clearActive := func() {
					cancel()
					execMu.Lock()
					if activeReqID == reqID {
						activeReqID = ""
						activeCancel = nil
					}
					execMu.Unlock()
				}
				defer clearActive()

				var res ResultPayload
				func() {
					defer func() {
						if r := recover(); r != nil {
							fmt.Fprintf(cfg.Stderr, "worker: execute handler panic: %v\n", r)
							res = ResultPayload{
								StepID:   p.StepID,
								Success:  false,
								Error:    fmt.Sprintf("execute handler panic: %v", r),
								ExitCode: 1,
							}
						}
					}()
					res = cfg.Handler(execCtx, fencing, p)
				}()

				if res.StepID == "" {
					res.StepID = p.StepID
				}
				// Clear active execution state before writing MsgResult so a
				// caller that immediately dispatches the next MsgExecute upon
				// receiving MsgResult never races with worker_busy.
				clearActive()

				f := fencing
				resEnv, err := NewEnvelope(MsgResult, reqID, 0, &f, res)
				if err != nil {
					fmt.Fprintf(cfg.Stderr, "worker: build result envelope: %v\n", err)
					return
				}
				if _, err := writer.WriteEnvelope(resEnv); err != nil {
					fmt.Fprintf(cfg.Stderr, "worker: write result: %v\n", err)
				}
			}()

		case MsgBrokerResponse:
			if !helloReceived {
				err := fmt.Errorf("%w: broker_resp before hello", ErrMalformedMessage)
				fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
				sendError(env.RequestID, "handshake_required", err.Error(), true)
				return err
			}
			if err := checkOptionalFencing(env); err != nil {
				return err
			}
			brokerMu.Lock()
			ch := brokerPending[env.RequestID]
			if ch != nil {
				delete(brokerPending, env.RequestID)
			}
			brokerMu.Unlock()
			if ch != nil {
				ch <- env
				close(ch)
			}

		case MsgCancel:
			if !helloReceived {
				err := fmt.Errorf("%w: cancel before hello", ErrMalformedMessage)
				fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
				sendError(env.RequestID, "handshake_required", err.Error(), true)
				return err
			}
			if err := checkOptionalFencing(env); err != nil {
				return err
			}
			p := payload.(CancelPayload)
			execMu.Lock()
			if activeReqID == p.TargetRequestID && activeCancel != nil {
				activeCancel()
			}
			execMu.Unlock()

		default:
			err := fmt.Errorf("%w: unsupported inbound message %q", ErrMalformedMessage, env.Type)
			fmt.Fprintf(cfg.Stderr, "worker: %v\n", err)
			sendError(env.RequestID, "unexpected_message", err.Error(), true)
			return err
		}
	}
}

func defaultExecuteHandler(_ context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
	return ResultPayload{
		StepID:   req.StepID,
		Success:  false,
		Error:    "standalone worker execution handler is not configured in Phase 15B",
		ExitCode: 1,
	}
}

func errorCodeFor(err error) string {
	switch {
	case errors.Is(err, ErrUnsupportedVersion):
		return "unsupported_version"
	case errors.Is(err, ErrUnknownMessageType):
		return "unknown_message_type"
	case errors.Is(err, ErrInvalidRequestID):
		return "invalid_request_id"
	case errors.Is(err, ErrInvalidSequence):
		return "invalid_sequence"
	case errors.Is(err, ErrInvalidFencing):
		return "invalid_fencing"
	case errors.Is(err, ErrFencingMismatch):
		return "fencing_mismatch"
	case errors.Is(err, ErrFrameTooLarge):
		return "frame_too_large"
	case errors.Is(err, ErrIncompleteFrame):
		return "incomplete_frame"
	case errors.Is(err, ErrEmptyFrame):
		return "empty_frame"
	default:
		return "malformed_message"
	}
}

type stdioBrokerCaller struct {
	writer  *FrameWriter
	fencing FencingHeader
	seq     *atomic.Uint64
	mu      *sync.Mutex
	pending map[string]chan Envelope
	closed  *bool
}

func (b *stdioBrokerCaller) CallBroker(ctx context.Context, req BrokerRequestPayload) (BrokerResponsePayload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BrokerResponsePayload{}, err
	}
	reqID := fmt.Sprintf("broker-%d", b.seq.Add(1))
	f := b.fencing
	env, err := NewEnvelope(MsgBrokerRequest, reqID, 0, &f, req)
	if err != nil {
		return BrokerResponsePayload{}, err
	}

	ch := make(chan Envelope, 1)
	b.mu.Lock()
	if *b.closed {
		b.mu.Unlock()
		return BrokerResponsePayload{}, errors.New("worker stdio: broker channel closed")
	}
	b.pending[reqID] = ch
	b.mu.Unlock()

	if _, err := b.writer.WriteEnvelope(env); err != nil {
		b.mu.Lock()
		delete(b.pending, reqID)
		b.mu.Unlock()
		return BrokerResponsePayload{}, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return BrokerResponsePayload{}, errors.New("worker stdio: broker channel closed")
		}
		p, err := resp.DecodePayload()
		if err != nil {
			return BrokerResponsePayload{}, err
		}
		return p.(BrokerResponsePayload), nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, reqID)
		b.mu.Unlock()
		return BrokerResponsePayload{}, ctx.Err()
	}
}
