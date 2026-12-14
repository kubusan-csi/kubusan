// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/digitalocean/go-qemu/qmp"
)

// This file implements the issue #321 (KSA-32) fix: every QMP
// exchange with qemu-storage-daemon gets a hard deadline, even though
// the vendored qmp.SocketMonitor only ever bounds the initial dial.
// Its Connect reads the banner without a deadline and its Run writes
// the command and blocks on the monitor stream with no context
// support at all, so a wedged daemon used to wedge the export
// lifecycle and every health check riding behind it forever.
//
// The vendored library must not be edited (CONTRIBUTING: committed
// vendor/ is generator output), so the deadline lives in OUR package,
// on top of the library, as boundedMonitor: for each command it
// derives a budget from the caller context, and when that budget runs
// out it CLOSES the underlying connection -- the only way to make the
// blocked read/write in SocketMonitor.Run return -- and drops the
// connection so the next command dials a fresh one.  The error is
// never swallowed: it is flagged errQmpStalled, meaning "the daemon
// may or may not have applied the command", and callers whose
// commands could have landed (blockdev-add, block-export-add) resolve
// the ambiguity by querying the backend before deciding.

const (
	// qmpDialTimeout bounds the socket dial itself -- the one window
	// the vendored library already honours (net.DialTimeout).  The
	// daemon is a companion container on the same pod, so this stays
	// short.
	qmpDialTimeout = 100 * time.Millisecond
)

// qmpCommandTimeout is the per-command floor: budget for ONE QMP
// exchange (handshake, command, reply).  The caller's context deadline
// is honoured when it is tighter; when the context carries no deadline
// at all (the plain reconcile ctx does not), this bound applies, so no
// single QMP command can stall a reconcile or a health check
// indefinitely.  It is a var so tests can run on a short clock; 30s is
// already orders of magnitude above a healthy q-s-d round trip, and
// the daemon serialises commands anyway, so a longer legitimate
// operation is indistinguishable from a wedge at this layer -- and the
// ambiguous-completion verification above turns "cut off too early"
// into either a proven success or a safe retry.
var qmpCommandTimeout = 30 * time.Second

// errQmpStalled marks the one failure mode whose backend effect is
// UNKNOWN: the command (or handshake) was cut off at its deadline or
// by context cancellation and the connection closed underneath it.
// The daemon may have applied the command before the cut, so callers
// MUST verify through a fresh query before concluding failure or
// replaying -- never assume.  Anything else (a QMP error reply, a
// clean transport teardown) is an ordinary error the daemon or the
// stream itself actually reported.
var errQmpStalled = errors.New("QMP exchange cut off at its deadline; backend state unknown")

// isQmpStalled reports whether err is the ambiguous "stalled" failure
// described on errQmpStalled.
func isQmpStalled(err error) bool {
	return errors.Is(err, errQmpStalled)
}

// qmpRunner is the context-aware QMP command interface the export
// lifecycle talks to: boundedMonitor supplies it in production, tests
// inject scripted fakes.
type qmpRunner interface {
	Run(ctx context.Context, command []byte) ([]byte, error)
	Disconnect() error
}

// commandBudget returns the deadline budget for one QMP exchange:
// whatever is left of the caller's context, capped at
// qmpCommandTimeout.  A negative result means the context is already
// spent.
func commandBudget(ctx context.Context) time.Duration {
	budget := qmpCommandTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if left := time.Until(deadline); left < budget {
			budget = left
		}
	}
	return budget
}

// socketDialer returns the production dial function for a
// boundedMonitor: dial the unix socket at path (under
// qmpDialTimeout) and complete the QMP handshake under
// boundedHandshake.
func socketDialer(path string) func(ctx context.Context) (qmp.Monitor, error) {
	return func(ctx context.Context) (qmp.Monitor, error) {
		monitor, err := qmp.NewSocketMonitor("unix", path, qmpDialTimeout)
		if err != nil {
			return nil, fmt.Errorf("could not dial the q-s-d QMP socket %q: %w", path, err)
		}
		if err := boundedHandshake(ctx, monitor); err != nil {
			_ = monitor.Disconnect()
			return nil, err
		}
		return monitor, nil
	}
}

// boundedHandshake runs the library's Connect -- which reads the
// daemon's greeting and completes the qmp_capabilities exchange with
// NO deadline of its own -- under the command budget.  On expiry the
// connection is closed so the blocked banner read returns; Connect
// itself never hangs this way past its budget, and the error is
// reported as stalled (a daemon that will not greet is exactly the
// wedge this issue is about).
func boundedHandshake(ctx context.Context, mon qmp.Monitor) error {
	budget := commandBudget(ctx)

	errCh := make(chan error, 1)
	go func() { errCh <- mon.Connect() }()

	timer := time.NewTimer(budget)
	defer timer.Stop()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		_ = mon.Disconnect()
		// Closing the socket unblocks the vendored banner read;
		// wait for it so no goroutine or fd outlives this call,
		// and keep its transport verdict for the error text.
		cause := <-errCh
		return fmt.Errorf("%w: QMP handshake interrupted before the daemon completed it (%v, transport said %v)", errQmpStalled, ctx.Err(), cause)
	case <-timer.C:
		_ = mon.Disconnect()
		cause := <-errCh
		return fmt.Errorf("%w: QMP handshake did not complete within %v (transport said %v)", errQmpStalled, budget, cause)
	}
}

// boundedMonitor wraps a qmp.Monitor with per-command deadlines
// (issue #321).  It holds at most one live connection; nil means "not
// connected, the next Run must dial".  A deadline expiry or context
// cancellation closes the connection and drops it, so the NEXT
// command reconnects cleanly; an error the underlying monitor itself
// reported also drops the connection, because the stream may be
// desynchronised or half-closed and a fresh connection is the only
// trustworthy state.  Ordering is preserved by design: one command at
// a time on this monitor, in the caller's order -- the wrapper bounds
// each command, it never reorders or parallelises them.  Like the
// SocketMonitor underneath, it is not safe for concurrent use; each
// export-lifecycle flow owns one.
type boundedMonitor struct {
	// dial establishes (and handshakes) one fresh connection.
	dial func(ctx context.Context) (qmp.Monitor, error)

	// mon is the live connection, nil when the next Run must dial.
	mon qmp.Monitor
}

var _ qmpRunner = (*boundedMonitor)(nil)

// ensureConnected dials if necessary; connectQmp calls it so a dead
// daemon fails at the start of a flow rather than mid-command.
func (b *boundedMonitor) ensureConnected(ctx context.Context) error {
	if b.mon != nil {
		return nil
	}
	mon, err := b.dial(ctx)
	if err != nil {
		return err
	}
	b.mon = mon
	return nil
}

// Run sends one QMP command under commandBudget(ctx).  If the budget
// or the caller's context expires first, the underlying connection is
// closed -- that is what forces the vendored monitor's blocked write
// or stream read to return -- and the error is wrapped in
// errQmpStalled: the command may still have landed in the daemon, so
// the caller must verify backend state (see BlockdevAdd and
// BlockExportAdd) instead of assuming.  The error is always returned,
// never swallowed.
func (b *boundedMonitor) Run(ctx context.Context, command []byte) ([]byte, error) {
	budget := commandBudget(ctx)
	if budget <= 0 {
		// The command was never sent, so the backend is
		// definitely untouched: a plain context error, not
		// an ambiguous stall.
		return nil, fmt.Errorf("QMP command not sent, caller deadline already spent: %w", ctx.Err())
	}

	if err := b.ensureConnected(ctx); err != nil {
		return nil, err
	}

	type result struct {
		buf []byte
		err error
	}
	res := make(chan result, 1)
	mon := b.mon
	go func() {
		buf, err := mon.Run(command)
		res <- result{buf: buf, err: err}
	}()

	timer := time.NewTimer(budget)
	defer timer.Stop()

	select {
	case r := <-res:
		if r.err != nil {
			// The monitor itself reported failure (QMP error
			// reply or transport teardown).  Drop the
			// connection: a fresh one is the only state to
			// trust for the next command, and reconnecting
			// is cheap on a companion socket.
			b.disconnect()
		}
		return r.buf, r.err
	case <-ctx.Done():
		b.disconnect()
		r := <-res // the socket close above unblocks the command goroutine
		return nil, fmt.Errorf("%w: command interrupted before its reply (%v, transport said %v)", errQmpStalled, ctx.Err(), r.err)
	case <-timer.C:
		b.disconnect()
		r := <-res // the socket close above unblocks the command goroutine
		return nil, fmt.Errorf("%w: QMP command did not complete within %v (transport said %v)", errQmpStalled, budget, r.err)
	}
}

// Disconnect closes the live connection, if any; the monitor stays
// usable and the next Run dials a fresh one.
func (b *boundedMonitor) Disconnect() error {
	mon := b.mon
	b.mon = nil
	if mon == nil {
		return nil
	}
	return mon.Disconnect()
}

// disconnect drops the live connection, ignoring the close error: the
// reason the connection is being dropped is already being reported by
// the caller.
func (b *boundedMonitor) disconnect() {
	_ = b.Disconnect()
}
