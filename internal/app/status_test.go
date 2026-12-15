package app

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/liquidcatmofu/mcwarden/internal/minecraft"
	"github.com/liquidcatmofu/mcwarden/internal/runtime"
)

type nonGenerationalRuntime struct {
	state    runtime.State
	stateErr error
	calls    []string
}

func (r *nonGenerationalRuntime) Start(context.Context) error {
	r.calls = append(r.calls, "start")
	return nil
}

func (r *nonGenerationalRuntime) State(context.Context) (runtime.State, error) {
	r.calls = append(r.calls, "state")
	return r.state, r.stateErr
}

func (r *nonGenerationalRuntime) Signal(_ context.Context, sig runtime.Signal) error {
	r.calls = append(r.calls, string(sig))
	return nil
}

func (r *nonGenerationalRuntime) Wait(context.Context) (runtime.ExitStatus, error) {
	r.calls = append(r.calls, "wait")
	return runtime.ExitStatus{}, nil
}

type statusGenerationRuntime struct {
	state           runtime.State
	stateErr        error
	generations     []string
	generationOK    bool
	generationErr   error
	generationCalls int
	calls           []string
}

func (r *statusGenerationRuntime) Start(context.Context) error { return nil }

func (r *statusGenerationRuntime) State(context.Context) (runtime.State, error) {
	r.calls = append(r.calls, "state")
	return r.state, r.stateErr
}

func (r *statusGenerationRuntime) Signal(context.Context, runtime.Signal) error { return nil }

func (r *statusGenerationRuntime) Wait(context.Context) (runtime.ExitStatus, error) {
	return runtime.ExitStatus{}, nil
}

func (r *statusGenerationRuntime) Generation(ctx context.Context) (string, bool, error) {
	r.calls = append(r.calls, "generation")
	r.generationCalls++
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if r.generationErr != nil {
		return "", false, r.generationErr
	}
	if !r.generationOK {
		return "", false, nil
	}
	if len(r.generations) == 0 {
		return "", false, nil
	}
	idx := r.generationCalls - 1
	if idx >= len(r.generations) {
		idx = len(r.generations) - 1
	}
	return r.generations[idx], true, nil
}

type recordingObserver struct {
	observedKeys []string
	state        minecraft.State
	err          error
}

func (o *recordingObserver) State(_ context.Context, generation string) (minecraft.State, error) {
	o.observedKeys = append(o.observedKeys, generation)
	return o.state, o.err
}

func TestStatusGenerationRunningWithoutObserver(t *testing.T) {
	rt := &statusGenerationRuntime{
		state:        runtime.Running,
		generations:  []string{"opaque-gen-1"},
		generationOK: true,
	}
	status, err := (Service{Runtime: rt}).Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.Runtime.State != runtime.Running {
		t.Fatalf("state=%q", status.Runtime.State)
	}
	if status.Runtime.Generation == nil || *status.Runtime.Generation != "opaque-gen-1" {
		t.Fatalf("generation=%v", status.Runtime.Generation)
	}
	if !reflect.DeepEqual(rt.calls, []string{"state", "generation"}) {
		t.Fatalf("calls=%v want [state generation]", rt.calls)
	}
	if status.Minecraft.State != minecraft.Unknown || status.Minecraft.Capabilities != nil || status.Minecraft.Error == "" {
		t.Fatalf("minecraft=%+v", status.Minecraft)
	}
}

func TestStatusGenerationSharedWithReadinessObserver(t *testing.T) {
	rt := &statusGenerationRuntime{
		state:        runtime.Running,
		generations:  []string{"opaque-gen-first", "opaque-gen-second"},
		generationOK: true,
	}
	obs := &recordingObserver{state: minecraft.Running}
	status, err := (Service{Runtime: rt, Minecraft: &fake{}, Observer: obs}).Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.Runtime.Generation == nil || *status.Runtime.Generation != "opaque-gen-first" {
		t.Fatalf("generation=%v", status.Runtime.Generation)
	}
	if status.Minecraft.State != minecraft.Running {
		t.Fatalf("minecraft=%+v", status.Minecraft)
	}
	if rt.generationCalls != 1 {
		t.Fatalf("generation calls=%d want 1", rt.generationCalls)
	}
	if !reflect.DeepEqual(obs.observedKeys, []string{"opaque-gen-first"}) {
		t.Fatalf("observer keys=%v want [opaque-gen-first]", obs.observedKeys)
	}
	if !reflect.DeepEqual(rt.calls, []string{"state", "generation"}) {
		t.Fatalf("calls=%v want [state generation]", rt.calls)
	}
}

func TestStatusGenerationNonGenerationalRuntime(t *testing.T) {
	rt := &nonGenerationalRuntime{state: runtime.Running}
	obs := &recordingObserver{state: minecraft.Running}
	status, err := (Service{Runtime: rt, Observer: obs}).Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.Runtime.State != runtime.Running || status.Runtime.Generation != nil {
		t.Fatalf("runtime=%+v", status.Runtime)
	}
	if status.Minecraft.State != minecraft.Unknown || len(obs.observedKeys) != 0 {
		t.Fatalf("minecraft=%+v observer keys=%v", status.Minecraft, obs.observedKeys)
	}
}

func TestStatusGenerationErrorDistinctFromRuntimeStateError(t *testing.T) {
	t.Run("generation failure without observer keeps status successful", func(t *testing.T) {
		rt := &statusGenerationRuntime{
			state:         runtime.Running,
			generationErr: errTransport,
		}
		status, err := (Service{Runtime: rt, Minecraft: &fake{}}).Status(context.Background())
		if err != nil {
			t.Fatalf("generation failure must not fail runtime status: %v", err)
		}
		if status.Runtime.State != runtime.Running || status.Runtime.Generation != nil {
			t.Fatalf("runtime=%+v", status.Runtime)
		}
		if status.Minecraft.State != minecraft.Unknown || status.Minecraft.Error != "" {
			t.Fatalf("minecraft=%+v", status.Minecraft)
		}
	})

	t.Run("generation failure with observer records minecraft error and keeps status successful", func(t *testing.T) {
		rt := &statusGenerationRuntime{
			state:         runtime.Running,
			generationErr: errTransport,
		}
		obs := &recordingObserver{state: minecraft.Running}
		status, err := (Service{Runtime: rt, Observer: obs}).Status(context.Background())
		if err != nil {
			t.Fatalf("generation failure must not fail runtime status: %v", err)
		}
		if status.Runtime.State != runtime.Running || status.Runtime.Generation != nil {
			t.Fatalf("runtime=%+v", status.Runtime)
		}
		if status.Minecraft.State != minecraft.Unknown || status.Minecraft.Error == "" || len(obs.observedKeys) != 0 {
			t.Fatalf("minecraft=%+v observer keys=%v", status.Minecraft, obs.observedKeys)
		}
	})

	t.Run("runtime state failure returns error", func(t *testing.T) {
		rt := &statusGenerationRuntime{
			state:        runtime.Unknown,
			stateErr:     errTransport,
			generations:  []string{"opaque-gen-1"},
			generationOK: true,
		}
		status, err := (Service{Runtime: rt}).Status(context.Background())
		if !errors.Is(err, errTransport) {
			t.Fatalf("err=%v want %v", err, errTransport)
		}
		if status.Runtime.State != runtime.Unknown || status.Runtime.Generation != nil {
			t.Fatalf("runtime=%+v", status.Runtime)
		}
		if rt.generationCalls != 0 {
			t.Fatalf("generation must not be queried when runtime state fails: calls=%v", rt.calls)
		}
	})

	t.Run("context canceled during generation fails with cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rt := &statusGenerationRuntime{state: runtime.Running}
		if _, err := (Service{Runtime: rt}).Status(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v want context.Canceled", err)
		}
	})
}

func TestStatusGenerationStoppedAndUnknownAreNull(t *testing.T) {
	for _, state := range []runtime.State{runtime.Stopped, runtime.Unknown} {
		t.Run(string(state), func(t *testing.T) {
			rt := &statusGenerationRuntime{
				state:        state,
				generations:  []string{"stale-gen"},
				generationOK: true,
			}
			obs := &recordingObserver{state: minecraft.Running}
			status, err := (Service{Runtime: rt, Minecraft: &fake{}, Observer: obs}).Status(context.Background())
			if err != nil {
				t.Fatalf("status: %v", err)
			}
			if status.Runtime.State != state || status.Runtime.Generation != nil {
				t.Fatalf("runtime=%+v", status.Runtime)
			}
			if rt.generationCalls != 0 {
				t.Fatalf("generation must not be queried when state=%s: calls=%v", state, rt.calls)
			}
			if len(obs.observedKeys) != 0 {
				t.Fatalf("observer called when state=%s: %v", state, obs.observedKeys)
			}
		})
	}
}

func TestStatusJSONCompatibility(t *testing.T) {
	t.Run("running with generation", func(t *testing.T) {
		rt := &statusGenerationRuntime{
			state:        runtime.Running,
			generations:  []string{"opaque-generation-key"},
			generationOK: true,
		}
		status, err := (Service{Runtime: rt, Minecraft: &fake{}}).Status(context.Background())
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		raw, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		rtMap := decoded["runtime"].(map[string]any)
		if rtMap["state"] != "running" || rtMap["generation"] != "opaque-generation-key" {
			t.Fatalf("runtime json=%s", raw)
		}
		mcMap := decoded["minecraft"].(map[string]any)
		if mcMap["state"] != "unknown" {
			t.Fatalf("minecraft json=%s", raw)
		}
		caps := mcMap["capabilities"].(map[string]any)
		if caps["command"] != true || caps["readiness"] != false {
			t.Fatalf("capabilities json=%s", raw)
		}
	})

	t.Run("stopped emits explicit null generation", func(t *testing.T) {
		rt := &statusGenerationRuntime{state: runtime.Stopped}
		status, err := (Service{Runtime: rt}).Status(context.Background())
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		raw, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		rtMap := decoded["runtime"].(map[string]any)
		val, exists := rtMap["generation"]
		if !exists || val != nil {
			t.Fatalf("expected explicit generation:null in %s", raw)
		}
	})
}
