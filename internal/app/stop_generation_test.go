package app

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/liquidcatmofu/mcwarden/internal/minecraft"
	"github.com/liquidcatmofu/mcwarden/internal/runtime"
	"github.com/liquidcatmofu/mcwarden/internal/state"
)

func genPtr(key string) *string {
	return &key
}

type hookedLedger struct {
	store    *state.OperationStore
	onUpdate func(rec state.OperationRecord)
	updates  int
}

func (l *hookedLedger) Load() (state.OperationRecord, bool, error) {
	return l.store.Load()
}

func (l *hookedLedger) Update(ctx context.Context, fn func(state.OperationRecord, bool) (state.OperationRecord, bool, error)) (state.OperationRecord, bool, error) {
	rec, changed, err := l.store.Update(ctx, fn)
	if err == nil && changed {
		l.updates++
		if l.onUpdate != nil {
			l.onUpdate(rec)
		}
	}
	return rec, changed, err
}

func TestStopIfGenerationMatches(t *testing.T) {
	store := newOperationStore(t, "rail")
	f := &fake{state: runtime.Running, generation: "gen-a", generationOK: true}
	result, err := (Service{Runtime: f, Minecraft: f, OperationStore: store}).Stop(context.Background(), StopOptions{
		Timeout:      time.Second,
		IfGeneration: genPtr("gen-a"),
	})
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if result.State != minecraft.Stopped || !reflect.DeepEqual(result.Events, []Event{StopRequested, Stopped}) {
		t.Fatalf("result=%+v", result)
	}
	// Initial state check, pre-RCON recheck, stop command, and wait.
	if !reflect.DeepEqual(f.calls, []string{"state", "state", "stop", "wait"}) {
		t.Fatalf("calls=%v", f.calls)
	}
	rec := loadOperations(t, store)
	if rec.Desired != state.DesiredStopped {
		t.Fatalf("desired=%q", rec.Desired)
	}
	if len(rec.ExitIntents) != 1 || rec.ExitIntents[0].Generation != "gen-a" ||
		rec.ExitIntents[0].Operation != state.ExitStop || rec.ExitIntents[0].Phase != state.IntentAccepted {
		t.Fatalf("intents=%+v", rec.ExitIntents)
	}
}

func TestStopIfGenerationInitialRejectionLeavesDesiredAndIntentUntouched(t *testing.T) {
	tests := []struct {
		name     string
		rt       func() (runtime.Runtime, func() []string)
		ifGen    *string
		wantErr  error
		wantCode int
	}{
		{
			name: "mismatch",
			rt: func() (runtime.Runtime, func() []string) {
				f := &fake{state: runtime.Running, generation: "gen-b", generationOK: true}
				return f, func() []string { return f.calls }
			},
			ifGen:    genPtr("gen-a"),
			wantErr:  ErrGenerationMismatch,
			wantCode: 1,
		},
		{
			name: "generation unavailable",
			rt: func() (runtime.Runtime, func() []string) {
				f := &fake{state: runtime.Running, generationOK: false}
				return f, func() []string { return f.calls }
			},
			ifGen:    genPtr("gen-a"),
			wantErr:  ErrStateUnknown,
			wantCode: 1,
		},
		{
			name: "generation error",
			rt: func() (runtime.Runtime, func() []string) {
				f := &fake{state: runtime.Running, generationErr: errTransport}
				return f, func() []string { return f.calls }
			},
			ifGen:    genPtr("gen-a"),
			wantErr:  errTransport,
			wantCode: 1,
		},
		{
			name: "non-generational runtime",
			rt: func() (runtime.Runtime, func() []string) {
				r := &nonGenerationalRuntime{state: runtime.Running}
				return r, func() []string { return r.calls }
			},
			ifGen:    genPtr("gen-a"),
			wantErr:  ErrUnsupported,
			wantCode: 5,
		},
		{
			name: "empty generation key",
			rt: func() (runtime.Runtime, func() []string) {
				f := &fake{state: runtime.Running, generation: "gen-a", generationOK: true}
				return f, func() []string { return f.calls }
			},
			ifGen:    genPtr(""),
			wantErr:  ErrInvalid,
			wantCode: 2,
		},
		{
			name: "stopped runtime",
			rt: func() (runtime.Runtime, func() []string) {
				f := &fake{state: runtime.Stopped, generation: "gen-a", generationOK: true}
				return f, func() []string { return f.calls }
			},
			ifGen:    genPtr("gen-a"),
			wantErr:  ErrNotRunning,
			wantCode: 3,
		},
		{
			name: "unknown runtime state",
			rt: func() (runtime.Runtime, func() []string) {
				r := &nonGenerationalRuntime{state: runtime.Unknown}
				return r, func() []string { return r.calls }
			},
			ifGen:    genPtr("gen-a"),
			wantErr:  ErrStateUnknown,
			wantCode: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newOperationStore(t, "rail")
			// Seed existing desired state so we verify it is never overwritten.
			if _, _, err := store.Update(context.Background(), func(rec state.OperationRecord, _ bool) (state.OperationRecord, bool, error) {
				rec.Desired = state.DesiredRunning
				return rec, true, nil
			}); err != nil {
				t.Fatal(err)
			}

			rt, calls := tt.rt()
			mc := &fake{state: runtime.Running}
			result, err := (Service{Runtime: rt, Minecraft: mc, OperationStore: store}).Stop(context.Background(), StopOptions{
				Timeout:      time.Second,
				IfGeneration: tt.ifGen,
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err=%v want %v", err, tt.wantErr)
			}
			if gotCode := ExitCode(err); gotCode != tt.wantCode {
				t.Fatalf("ExitCode(%v)=%d want %d", err, gotCode, tt.wantCode)
			}
			if len(result.Events) != 0 {
				t.Fatalf("events=%v want empty", result.Events)
			}
			if len(mc.calls) != 0 {
				t.Fatalf("RCON must not be called: %v", mc.calls)
			}
			for _, call := range calls() {
				if call != "state" {
					t.Fatalf("unexpected runtime call: %v", calls())
				}
			}
			rec := loadOperations(t, store)
			if rec.Desired != state.DesiredRunning {
				t.Fatalf("desired changed from running to %q", rec.Desired)
			}
			if len(rec.ExitIntents) != 0 {
				t.Fatalf("exit intents written on initial rejection: %+v", rec.ExitIntents)
			}
		})
	}
}

func TestStopIfGenerationChecksLockBeforeGeneration(t *testing.T) {
	rt := &statusGenerationRuntime{
		state:        runtime.Running,
		generations:  []string{"gen-a"},
		generationOK: true,
	}
	service := stateService(t, rt, "rail")
	mc := &fake{state: runtime.Running}
	service.Minecraft = mc
	store, err := service.StateStore()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()

	_, err = service.Stop(context.Background(), StopOptions{
		Timeout:      time.Second,
		IfGeneration: genPtr("gen-a"),
	})
	if !errors.Is(err, state.ErrBusy) {
		t.Fatalf("err=%v want state.ErrBusy", err)
	}
	if len(rt.calls) != 0 || rt.generationCalls != 0 || len(mc.calls) != 0 {
		t.Fatalf("lock conflict touched runtime/minecraft: rt=%v genCalls=%d mc=%v", rt.calls, rt.generationCalls, mc.calls)
	}
}

func TestStopIfGenerationReverifySuppressesRCON(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(f *fake)
		wantErr error
	}{
		{
			name: "generation changed before RCON",
			mutate: func(f *fake) {
				f.generation = "gen-b"
			},
			wantErr: ErrGenerationMismatch,
		},
		{
			name: "pinned target stopped before RCON",
			mutate: func(f *fake) {
				f.state = runtime.Stopped
			},
			wantErr: ErrNotRunning,
		},
		{
			name: "generation became unavailable before RCON",
			mutate: func(f *fake) {
				f.generationOK = false
			},
			wantErr: ErrStateUnknown,
		},
		{
			name: "generation read failed before RCON",
			mutate: func(f *fake) {
				f.generationErr = errTransport
			},
			wantErr: errTransport,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newOperationStore(t, "rail")
			f := &fake{state: runtime.Running, generation: "gen-a", generationOK: true}
			mutated := false
			ledger := &hookedLedger{
				store: store,
				onUpdate: func(rec state.OperationRecord) {
					if !mutated && len(rec.ExitIntents) == 1 && rec.ExitIntents[0].Phase == state.IntentPrepared {
						mutated = true
						tt.mutate(f)
					}
				},
			}
			result, err := (Service{Runtime: f, Minecraft: f, ledger: ledger}).Stop(context.Background(), StopOptions{
				Timeout:      time.Second,
				IfGeneration: genPtr("gen-a"),
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err=%v want %v", err, tt.wantErr)
			}
			if !mutated {
				t.Fatal("mutation hook did not run")
			}
			if len(result.Events) != 0 {
				t.Fatalf("events=%v want empty", result.Events)
			}
			if !reflect.DeepEqual(f.calls, []string{"state", "state"}) {
				t.Fatalf("RCON/wait/signal must be suppressed: calls=%v", f.calls)
			}
			rec := loadOperations(t, store)
			if len(rec.ExitIntents) != 0 {
				t.Fatalf("prepared exit intent was not cleaned up: %+v", rec.ExitIntents)
			}
		})
	}
}

func TestStopIfGenerationTimeoutNeverEscalates(t *testing.T) {
	f := &fake{
		state:        runtime.Running,
		generation:   "gen-a",
		generationOK: true,
		waits:        []error{context.DeadlineExceeded},
	}
	result, err := (Service{Runtime: f, Minecraft: f}).Stop(context.Background(), StopOptions{
		Timeout:      time.Millisecond,
		IfGeneration: genPtr("gen-a"),
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err=%v want ErrTimeout", err)
	}
	if !reflect.DeepEqual(result.Events, []Event{StopRequested, StopTimedOut}) {
		t.Fatalf("events=%v", result.Events)
	}
	if !reflect.DeepEqual(f.calls, []string{"state", "state", "stop", "wait"}) {
		t.Fatalf("calls=%v", f.calls)
	}
}

func TestStopUnconditionalRegression(t *testing.T) {
	t.Run("non-generational runtime still stops without condition", func(t *testing.T) {
		rt := &nonGenerationalRuntime{state: runtime.Running}
		mc := &fake{state: runtime.Running}
		result, err := (Service{Runtime: rt, Minecraft: mc}).Stop(context.Background(), StopOptions{Timeout: time.Second})
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
		if result.State != minecraft.Stopped || !reflect.DeepEqual(result.Events, []Event{StopRequested, Stopped}) {
			t.Fatalf("result=%+v", result)
		}
		if !reflect.DeepEqual(rt.calls, []string{"state", "wait"}) || !reflect.DeepEqual(mc.calls, []string{"stop"}) {
			t.Fatalf("rt=%v mc=%v", rt.calls, mc.calls)
		}
	})
}
