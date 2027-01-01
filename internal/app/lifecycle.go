package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/liquidcatmofu/mcwarden/internal/minecraft"
	"github.com/liquidcatmofu/mcwarden/internal/runtime"
	"github.com/liquidcatmofu/mcwarden/internal/state"
)

var (
	errWaitTimeout       = errors.New("lifecycle wait deadline exceeded")
	errStopCommandFailed = errors.New("minecraft stop command failed")
)

type Escalation int

const (
	StopOnly Escalation = iota
	WithTerm
	WithKill
)

type StopOptions struct {
	Timeout time.Duration
	// IfGeneration, when non-nil, requires the running runtime generation to
	// match its value before sending a Minecraft stop command. A pointer to an
	// empty string is rejected as ErrInvalid.
	IfGeneration *string
}

type StartOptions struct {
	StartTimeout time.Duration
	NoWait       bool
}

type RestartOptions struct {
	StartTimeout        time.Duration
	NoWait              bool
	StopTimeout         time.Duration
	TermTimeout         time.Duration
	KillTimeout         time.Duration
	Escalation          Escalation
	AllowSIGKILL        bool
	EscalateOnStopError bool
}

type Event string

const (
	StopRequested     Event = "stop_requested"
	StopCommandFailed Event = "stop_command_failed"
	StopTimedOut      Event = "stop_timed_out"
	TermSent          Event = "term_sent"
	TermTimedOut      Event = "term_timed_out"
	KillSent          Event = "kill_sent"
	KillTimedOut      Event = "kill_timed_out"
	Stopped           Event = "stopped"
	StartRequested    Event = "start_requested"
	ProcessStarted    Event = "process_started"
	StartupCompleted  Event = "startup_completed"
	StartupTimedOut   Event = "startup_timed_out"
	StartupExited     Event = "startup_exited"
)

// Result keeps operation events separate from the last observed lifecycle state.
// A timeout does not establish process exit or cancel server startup.
type Result struct {
	Events []Event             `json:"events"`
	State  minecraft.State     `json:"state"`
	Exit   *runtime.ExitStatus `json:"exit,omitempty"`
}

type Service struct {
	// ServerName is the selected server identity. Bootstrap always sets it so
	// agent events and future notification routing do not have to re-derive the
	// selection from configuration.
	ServerName string
	Runtime    runtime.Runtime
	Minecraft  minecraft.Control
	// Observer observes Minecraft readiness for an explicit Runtime generation.
	// It is separate from the command transport: RCON never proves readiness.
	Observer minecraft.Observer
	// RuntimeName is stored in state, for example "direct".
	RuntimeName string
	// StateStore opens the persisted identity store. Bootstrap sets it; a nil
	// value disables persistence for tests and runtimes without a host process.
	StateStore func() (*state.Store, error)
	// OperationLock serializes lifecycle mutations independently of identity persistence.
	OperationLock func() (*state.Lock, error)
	// OperationStore persists desired state and generation-scoped exit intents.
	// Bootstrap wires Operations instead so constructing a service does not
	// require the state directory. A nil pair disables persistence for tests and
	// runtimes without host state.
	OperationStore *state.OperationStore
	Operations     func() (*state.OperationStore, error)
	// ledger is a test seam for the subset of OperationStore used by lifecycle.
	ledger operationLedger
}

func (s Service) requireRunning(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.Runtime == nil {
		return ErrUnsupported
	}
	state, err := s.Runtime.State(ctx)
	if err != nil {
		return fmt.Errorf("runtime state: %w", err)
	}
	switch state {
	case runtime.Running:
		return nil
	case runtime.Stopped:
		return ErrNotRunning
	case runtime.Unknown:
		return fmt.Errorf("%w: runtime state is unknown", ErrStateUnknown)
	default:
		return fmt.Errorf("runtime state is %q", state)
	}
}

func (s Service) verifyGeneration(ctx context.Context, expected string) (string, error) {
	if expected == "" {
		return "", fmt.Errorf("expected generation must not be empty: %w", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, ok := s.Runtime.(runtime.Generational); !ok {
		return "", fmt.Errorf("runtime does not support generation matching: %w", ErrUnsupported)
	}
	generation, ok, err := s.generation(ctx)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("runtime generation: %w", err)
	}
	if !ok || generation == "" {
		return "", fmt.Errorf("runtime generation is unavailable: %w", ErrStateUnknown)
	}
	if generation != expected {
		return "", fmt.Errorf("%w: running generation does not match requested generation", ErrGenerationMismatch)
	}
	return generation, nil
}

// reverifyGeneration rechecks the pinned runtime's liveness and generation
// immediately before sending the Minecraft stop command. Because RCON and
// external runtime mutations (such as podman/systemd restarts) are not
// transactional, this narrows rather than eliminates the TOCTOU window.
func (s Service) reverifyGeneration(ctx context.Context, expected string) error {
	if err := s.requireRunning(ctx); err != nil {
		return err
	}
	_, err := s.verifyGeneration(ctx, expected)
	return err
}

func (s Service) graceful(ctx context.Context, m *mutation, timeout time.Duration, expectedGeneration *string, result *Result, operation state.ExitOperation) error {
	if err := s.requireRunning(ctx); err != nil {
		return err
	}
	var generation string
	var hasGeneration bool
	if expectedGeneration != nil {
		var err error
		generation, err = s.verifyGeneration(ctx, *expectedGeneration)
		if err != nil {
			return err
		}
		hasGeneration = true
	}
	if s.Minecraft == nil {
		return ErrUnsupported
	}
	caps, err := s.Minecraft.Capabilities(ctx)
	if err != nil {
		return fmt.Errorf("minecraft capabilities: %w", err)
	}
	if !caps.Command {
		return ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Desired state is the user's requested target, not observed reality. It is
	// saved before the stop request and is never rolled back on failure.
	desired := state.DesiredStopped
	if operation == state.ExitRestart {
		desired = state.DesiredRunning
	}
	if err := s.saveDesired(ctx, desired); err != nil {
		return err
	}
	if !hasGeneration {
		generation, hasGeneration, err = s.generation(ctx)
		if err != nil {
			return fmt.Errorf("runtime generation: %w", err)
		}
	}
	hasPrepared := false
	if hasGeneration {
		hasPrepared, err = s.prepareExitIntent(ctx, generation, operation)
		if err != nil {
			return err
		}
	}
	if expectedGeneration != nil {
		if err := s.reverifyGeneration(ctx, *expectedGeneration); err != nil {
			if hasPrepared {
				_ = s.removePreparedExitIntent(ctx, generation, operation)
			}
			return err
		}
	}
	if err := s.Minecraft.Command(ctx, "stop"); err != nil {
		if hasPrepared {
			// Best effort: a leftover prepared intent classifies as unknown,
			// which is safer than a false intentional result.
			_ = s.removePreparedExitIntent(ctx, generation, operation)
		}
		return fmt.Errorf("minecraft stop: %w", errors.Join(errStopCommandFailed, err))
	}
	if hasPrepared {
		// The stop is already delivered. Losing the accepted metadata must not
		// roll back the lifecycle or prevent a restart from starting the new
		// generation; classification simply remains unknown.
		_ = s.acceptExitIntent(ctx, generation, operation)
	}
	result.Events = append(result.Events, StopRequested)
	result.State = minecraft.Stopping
	return s.wait(ctx, m, timeout, result, StopTimedOut)
}

func (s Service) wait(ctx context.Context, m *mutation, timeout time.Duration, result *Result, timedOut Event) error {
	child, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	exit, err := s.Runtime.Wait(child)
	// Parent cancellation/deadline is never a reason to escalate.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && child.Err() == context.DeadlineExceeded {
			result.Events = append(result.Events, timedOut)
			return fmt.Errorf("%s: %w", timedOut, errors.Join(ErrTimeout, errWaitTimeout))
		}
		return fmt.Errorf("wait for exit: %w", err)
	}
	result.Events = append(result.Events, Stopped)
	result.State = minecraft.Stopped
	result.Exit = &exit
	// Wait positively observed this generation exit, so its persisted identity
	// is no longer managed. Remove it now, under the same server lock, before a
	// restart tries to start the next generation. Only stale state may be
	// removed; managed or unverifiable state means another generation exists.
	if err := m.cleanExited(); err != nil {
		return fmt.Errorf("clean exited generation: %w", err)
	}
	return nil
}

// Start validates persisted state, locks the server, launches the process, and
// persists the new generation's identity. With NoWait it returns after process
// launch; otherwise it waits for the Minecraft readiness observer. When a
// readiness observer is configured, its evidence is prepared and bound even
// with NoWait so a later invocation can promote the same generation.
func (s Service) Start(ctx context.Context, opts StartOptions) (Result, error) {
	result := Result{Events: []Event{}, State: minecraft.Unknown}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	readiness, hasReadiness := s.Observer.(minecraft.ReadinessObserver)
	if !opts.NoWait && opts.StartTimeout <= 0 {
		return result, fmt.Errorf("start timeout must be positive: %w", ErrInvalid)
	}
	if !opts.NoWait && !hasReadiness {
		return result, ErrUnsupported
	}
	if hasReadiness {
		if _, ok := s.Runtime.(runtime.Generational); !ok {
			return result, ErrUnsupported
		}
	}
	m, err := s.beginMutation()
	if err != nil {
		return result, err
	}
	defer m.release()
	result.Events = append(result.Events, StartRequested)
	if err := s.saveDesired(ctx, state.DesiredRunning); err != nil {
		return result, err
	}
	if err := s.startGeneration(ctx, m, readiness); err != nil {
		return result, err
	}
	result.Events = append(result.Events, ProcessStarted)
	result.State = minecraft.Starting
	generation, err := s.bindReadiness(ctx, readiness)
	if err != nil {
		return result, err
	}
	if opts.NoWait {
		return result, nil
	}
	return result, s.awaitStartup(ctx, m, opts.StartTimeout, s.Observer, generation, &result)
}

// startGeneration is shared by Start and Restart and must be called with the
// server mutation lock held. When state is configured:
//
//   - managed state means the process is still the recorded generation;
//   - stale state must be cleaned explicitly by an operation that observed the
//     exit, or with "mcwarden state clean";
//   - unknown state is never treated as stopped;
//   - absent state still checks the runtime, which covers pidfile adoption.
//
// If the identity cannot be saved after launch, the new process is stopped
// again rather than left untracked, because an untracked process would allow a
// later invocation to start a second one. Prepare runs immediately before
// Runtime.Start so its boundary cannot include output from the new generation.
func (s Service) startGeneration(ctx context.Context, m *mutation, readiness minecraft.ReadinessObserver) error {
	if s.Runtime == nil {
		return ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.store == nil {
		if err := prepareReadiness(ctx, readiness); err != nil {
			return err
		}
		return s.Runtime.Start(ctx)
	}

	inspection, err := m.store.Inspect()
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	switch inspection.Status {
	case state.Managed:
		return fmt.Errorf("%w: %s", ErrAlreadyRunning, inspection.Reason)
	case state.Unknown:
		return fmt.Errorf("%w: %s", ErrStateUnknown, inspection.Reason)
	case state.Stale:
		return fmt.Errorf("%w: %s; run mcwarden state clean", ErrStaleState, inspection.Reason)
	}

	runtimeState, err := s.Runtime.State(ctx)
	if err != nil {
		return fmt.Errorf("runtime state: %w", err)
	}
	switch runtimeState {
	case runtime.Stopped:
	case runtime.Running:
		return fmt.Errorf("%w: runtime reports a running process", ErrAlreadyRunning)
	default:
		return fmt.Errorf("cannot start while runtime state is %q: %w", runtimeState, ErrStateUnknown)
	}
	if err := prepareReadiness(ctx, readiness); err != nil {
		return err
	}
	if err := s.Runtime.Start(ctx); err != nil {
		return fmt.Errorf("start: %w", err)
	}

	identity, ok := s.identity()
	if !ok {
		rollbackErr := errors.Join(s.rollbackStart(ctx), m.cleanExited())
		return fmt.Errorf("%w: runtime did not report process identity (rollback: %v)", ErrStateUnknown, rollbackErr)
	}
	runtimeName := s.RuntimeName
	if runtimeName == "" {
		runtimeName = "direct"
	}
	if err := m.store.Save(runtimeName, identity); err != nil {
		rollbackErr := errors.Join(s.rollbackStart(ctx), m.cleanExited())
		return fmt.Errorf("save process state: %w (rollback: %v)", err, rollbackErr)
	}
	return nil
}

func (s Service) identity() (state.Identity, bool) {
	identifiable, ok := s.Runtime.(runtime.Identifiable)
	if !ok {
		return state.Identity{}, false
	}
	id, ok := identifiable.Identity()
	if !ok {
		return state.Identity{}, false
	}
	return state.Identity{
		PID:         id.PID,
		PGID:        id.PGID,
		StartTime:   id.StartTime,
		Owned:       id.Owned,
		SignalGroup: id.SignalGroup,
	}, true
}

func prepareReadiness(ctx context.Context, observer minecraft.ReadinessObserver) error {
	if observer == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := observer.Prepare(ctx); err != nil {
		return fmt.Errorf("readiness prepare: %w", err)
	}
	return nil
}

// bindReadiness associates the just-started generation with the prepared
// observation boundary. It runs after Start and returns its error without
// rolling back: an observation failure is not permission to stop the server.
func (s Service) bindReadiness(ctx context.Context, observer minecraft.ReadinessObserver) (string, error) {
	if observer == nil {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	generation, ok, err := s.generation(ctx)
	if err != nil {
		return "", fmt.Errorf("readiness generation: %w", err)
	}
	if !ok {
		return "", fmt.Errorf("readiness generation is unavailable: %w", ErrStateUnknown)
	}
	if err := observer.Bind(ctx, generation); err != nil {
		return "", fmt.Errorf("readiness bind: %w", err)
	}
	return generation, nil
}

func (s Service) generation(ctx context.Context) (string, bool, error) {
	generational, ok := s.Runtime.(runtime.Generational)
	if !ok {
		return "", false, nil
	}
	return generational.Generation(ctx)
}

// rollbackStart stops a freshly started process whose identity could not be
// persisted. It uses its own deadline so caller cancellation cannot leave the
// process untracked.
func (s Service) rollbackStart(ctx context.Context) error {
	if ctx.Err() != nil {
		ctx = context.Background()
	}
	child, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	signalErr := s.Runtime.Signal(child, runtime.Kill)
	_, waitErr := s.Runtime.Wait(child)
	return errors.Join(signalErr, waitErr)
}

// Stop never sends OS signals, even on timeout, transport failure, or
// generation mismatch.
func (s Service) Stop(ctx context.Context, opts StopOptions) (Result, error) {
	result := Result{Events: []Event{}, State: minecraft.Unknown}
	if opts.Timeout <= 0 {
		return result, fmt.Errorf("stop timeout must be positive: %w", ErrInvalid)
	}
	if opts.IfGeneration != nil && *opts.IfGeneration == "" {
		return result, fmt.Errorf("expected generation must not be empty: %w", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	m, err := s.beginMutation()
	if err != nil {
		return result, err
	}
	defer m.release()
	err = s.graceful(ctx, m, opts.Timeout, opts.IfGeneration, &result, state.ExitStop)
	return result, err
}

// Restart escalates after its own wait timeout, or after a Minecraft stop
// command failure when EscalateOnStopError is explicitly enabled alongside
// TERM/KILL escalation. Start is called only after Wait positively confirms
// the old process exited. One server lock covers stop, escalation, state
// cleanup, and start.
func (s Service) Restart(ctx context.Context, opts RestartOptions) (Result, error) {
	result := Result{Events: []Event{}, State: minecraft.Unknown}
	if (!opts.NoWait && opts.StartTimeout <= 0) || opts.StopTimeout <= 0 || opts.Escalation < StopOnly || opts.Escalation > WithKill ||
		(opts.Escalation >= WithTerm && opts.TermTimeout <= 0) ||
		(opts.Escalation == WithKill && (opts.KillTimeout <= 0 || !opts.AllowSIGKILL)) ||
		(opts.EscalateOnStopError && opts.Escalation < WithTerm) {
		return result, fmt.Errorf("invalid restart timeout or escalation authorization: %w", ErrInvalid)
	}

	// Check readiness support before stopping a working server.
	if err := ctx.Err(); err != nil {
		return result, err
	}
	readiness, hasReadiness := s.Observer.(minecraft.ReadinessObserver)
	if !opts.NoWait && !hasReadiness {
		return result, ErrUnsupported
	}
	if hasReadiness {
		if _, ok := s.Runtime.(runtime.Generational); !ok {
			return result, ErrUnsupported
		}
	}
	m, err := s.beginMutation()
	if err != nil {
		return result, err
	}
	defer m.release()
	// Prepare is side-effect free on the server and validates the log before it
	// is too late: a bad path must not take down a healthy server only to fail
	// after the graceful stop. startGeneration prepares again immediately before
	// Start so the real boundary cannot include old-generation output.
	if err := prepareReadiness(ctx, readiness); err != nil {
		return result, err
	}
	err = s.graceful(ctx, m, opts.StopTimeout, nil, &result, state.ExitRestart)
	escalateOnStopErr := opts.EscalateOnStopError && errors.Is(err, errStopCommandFailed)
	if escalateOnStopErr && ctx.Err() == nil && opts.Escalation >= WithTerm {
		result.Events = append(result.Events, StopCommandFailed)
		if gen, hasGen, genErr := s.generation(ctx); genErr == nil && hasGen {
			if prepared, prepErr := s.prepareExitIntent(ctx, gen, state.ExitRestart); prepErr == nil && prepared {
				_ = s.acceptExitIntent(ctx, gen, state.ExitRestart)
			}
		}
	}
	termUnsupported := false
	if (errors.Is(err, errWaitTimeout) || escalateOnStopErr) && ctx.Err() == nil && opts.Escalation >= WithTerm {
		// Only an unsupported Signal(TERM), not an unsupported Wait or any
		// other TERM error, may skip to the explicitly authorized KILL stage.
		err = s.Runtime.Signal(ctx, runtime.Terminate)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if err != nil {
			termUnsupported = errors.Is(err, ErrUnsupported)
			err = fmt.Errorf("send %s: %w", runtime.Terminate, err)
		} else {
			result.Events = append(result.Events, TermSent)
			err = s.wait(ctx, m, opts.TermTimeout, &result, TermTimedOut)
		}
	}
	if (errors.Is(err, errWaitTimeout) || termUnsupported) && ctx.Err() == nil && opts.Escalation == WithKill {
		err = s.signalAndWait(ctx, m, runtime.Kill, KillSent, KillTimedOut, opts.KillTimeout, &result)
	}
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Events = append(result.Events, StartRequested)
	if err := s.startGeneration(ctx, m, readiness); err != nil {
		return result, err
	}
	result.Events = append(result.Events, ProcessStarted)
	result.State = minecraft.Starting
	result.Exit = nil
	generation, err := s.bindReadiness(ctx, readiness)
	if err != nil {
		return result, err
	}
	if opts.NoWait {
		return result, nil
	}
	err = s.awaitStartup(ctx, m, opts.StartTimeout, s.Observer, generation, &result)
	return result, err
}

func describeExit(exit runtime.ExitStatus) string {
	switch {
	case !exit.Known:
		return "exit status unknown"
	case exit.Signal != nil && exit.Signal.Name != "":
		return fmt.Sprintf("terminated by signal %s", exit.Signal.Name)
	case exit.Signal != nil:
		return fmt.Sprintf("terminated by signal %d", exit.Signal.Number)
	default:
		return fmt.Sprintf("exit code %d", exit.Code)
	}
}

func (s Service) signalAndWait(ctx context.Context, m *mutation, signal runtime.Signal, sent, timedOut Event, timeout time.Duration, result *Result) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.Runtime.Signal(ctx, signal); err != nil {
		return fmt.Errorf("send %s: %w", signal, err)
	}
	result.Events = append(result.Events, sent)
	return s.wait(ctx, m, timeout, result, timedOut)
}

// awaitStartup observes both process exit and Minecraft readiness. No signals or
// retries are issued on startup failure, timeout, observer error, or cancellation.
// A confirmed exit during startup also removes the new generation's state so a
// retry is not blocked by a stale record.
func (s Service) awaitStartup(ctx context.Context, m *mutation, timeout time.Duration, observer minecraft.Observer, generation string, result *Result) error {
	child, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	finish := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if child.Err() == context.DeadlineExceeded {
			result.Events = append(result.Events, StartupTimedOut)
			return fmt.Errorf("startup: %w", ErrTimeout)
		}
		return err
	}
	for {
		if err := child.Err(); err != nil {
			return finish(err)
		}
		state, err := s.Runtime.State(child)
		if err != nil {
			return finish(fmt.Errorf("startup runtime state: %w", err))
		}
		if state == runtime.Stopped {
			result.State = minecraft.Stopped
			result.Events = append(result.Events, StartupExited)
			exit, err := s.Runtime.Wait(child)
			if err != nil {
				return finish(fmt.Errorf("startup exit: %w", err))
			}
			result.Exit = &exit
			if cleanErr := m.cleanExited(); cleanErr != nil {
				return finish(fmt.Errorf("process exited before Minecraft startup completed (%s): %w", describeExit(exit), errors.Join(ErrStartupFailed, cleanErr)))
			}
			return fmt.Errorf("process exited before Minecraft startup completed (%s): %w", describeExit(exit), ErrStartupFailed)
		}
		if state == runtime.Running {
			mcState, err := observer.State(child, generation)
			if err != nil {
				return finish(fmt.Errorf("startup observation: %w", err))
			}
			if err := child.Err(); err != nil {
				return finish(err)
			}
			if mcState == minecraft.Running {
				// Recheck liveness after observation; never promote a known exited process.
				state, err = s.Runtime.State(child)
				if err != nil {
					return finish(fmt.Errorf("startup runtime state: %w", err))
				}
				if err := child.Err(); err != nil {
					return finish(err)
				}
				if state == runtime.Running {
					result.State = minecraft.Running
					result.Events = append(result.Events, StartupCompleted)
					return nil
				}
				if state == runtime.Stopped {
					continue
				}
			}
		}
		select {
		case <-child.Done():
			return finish(child.Err())
		case <-ticker.C:
		}
	}
}
