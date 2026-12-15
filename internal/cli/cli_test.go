package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/liquidcatmofu/mcwarden/internal/app"
	"github.com/liquidcatmofu/mcwarden/internal/minecraft"
	"github.com/liquidcatmofu/mcwarden/internal/runtime"
	"github.com/liquidcatmofu/mcwarden/internal/state"
)

func staticService(service app.Service) Loader {
	return func(string, string) (app.Service, error) { return service, nil }
}

func TestRun(t *testing.T) {
	for _, tt := range []struct {
		args []string
		code int
		json bool
	}{
		{[]string{"help"}, 0, false},
		{[]string{"version"}, 0, false},
		{[]string{"unknown"}, 2, false},
		{[]string{"status", "--json"}, 5, true},
		{[]string{"start", "--json"}, 5, true},
		{[]string{"start", "--no-wait", "--json"}, 5, true},
		{[]string{"start", "--start-timeout=0s", "--json"}, 2, true},
		{[]string{"stop", "--json"}, 5, true},
		{[]string{"restart", "--kill", "--json"}, 2, true},
		{[]string{"restart", "--force", "--json"}, 2, true},
		{[]string{"restart", "--kill", "--force", "--json"}, 5, true},
		{[]string{"stop", "--stop-timeout=0s", "--json"}, 2, true},
		{[]string{"stop", "--if-generation=", "--json"}, 2, true},
		{[]string{"stop", "--if-generation", "", "--json"}, 2, true},
		{[]string{"stop", "--if-generation="}, 2, false},
		{[]string{"stop", "--if-generation"}, 2, false},
		{[]string{"stop", "--term"}, 2, false},
		{[]string{"restart", "--no-wait", "--json"}, 5, true},
		{[]string{"restart", "--start-timeout=0s", "--json"}, 2, true},
		{[]string{"stop", "--no-wait"}, 2, false},
		{[]string{"restart", "-y"}, 2, false},
		{[]string{"status", "--json", "extra"}, 2, true},
	} {
		t.Run(join(tt.args), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := Run(context.Background(), tt.args, &out, &stderr, staticService(app.Service{}))
			if code != tt.code {
				t.Fatalf("code=%d want=%d stdout=%s stderr=%s", code, tt.code, &out, &stderr)
			}
			if tt.json {
				var result response
				if err := json.Unmarshal(out.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if result.ExitCode != code || (code != 0 && result.Error == "") || stderr.Len() != 0 {
					t.Fatalf("response=%+v stderr=%s", result, &stderr)
				}
			}
		})
	}
}

func TestGlobalFlagsAcceptBothPositions(t *testing.T) {
	cases := [][]string{
		{"-c", "/tmp/mc.toml", "-s", "rail", "status", "--json"},
		{"status", "-c", "/tmp/mc.toml", "-s", "rail", "--json"},
		{"--config=/tmp/mc.toml", "--server=rail", "status", "--json"},
		{"--json", "--server", "rail", "--config", "/tmp/mc.toml", "status"},
	}
	for _, args := range cases {
		t.Run(join(args), func(t *testing.T) {
			var gotConfig, gotServer string
			load := func(configPath, serverName string) (app.Service, error) {
				gotConfig, gotServer = configPath, serverName
				return app.Service{}, nil
			}
			var out, stderr bytes.Buffer
			code := Run(context.Background(), args, &out, &stderr, load)
			if code != 5 {
				t.Fatalf("code=%d stderr=%s", code, &stderr)
			}
			if gotConfig != "/tmp/mc.toml" || gotServer != "rail" {
				t.Fatalf("config=%q server=%q", gotConfig, gotServer)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr=%s", &stderr)
			}
		})
	}
}

func TestGlobalFlagMissingValue(t *testing.T) {
	var out, stderr bytes.Buffer
	code := Run(context.Background(), []string{"status", "-c"}, &out, &stderr, staticService(app.Service{}))
	if code != 2 || stderr.Len() == 0 {
		t.Fatalf("code=%d stderr=%s", code, &stderr)
	}
}

func TestLoaderError(t *testing.T) {
	load := func(string, string) (app.Service, error) {
		return app.Service{}, fmt.Errorf("%w: boom", app.ErrConfig)
	}
	var out, stderr bytes.Buffer
	code := Run(context.Background(), []string{"status", "--json"}, &out, &stderr, load)
	if code != 2 || stderr.Len() != 0 {
		t.Fatalf("code=%d stderr=%s", code, &stderr)
	}
	var result response
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 2 || result.Error == "" {
		t.Fatalf("response=%+v", result)
	}
}

func TestHelpAndVersionSkipLoader(t *testing.T) {
	load := func(string, string) (app.Service, error) {
		t.Fatal("loader must not be called")
		return app.Service{}, nil
	}
	for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}, {"version"}} {
		var out, stderr bytes.Buffer
		if code := Run(context.Background(), args, &out, &stderr, load); code != 0 {
			t.Fatalf("%v: code=%d stderr=%s", args, code, &stderr)
		}
	}
}

func TestStateCommands(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", stateDir)
	service := app.Service{StateStore: func() (*state.Store, error) { return state.Open("rail") }}

	for _, args := range [][]string{
		{"state", "show", "--json"},
		{"--json", "state", "show"},
		{"state", "clean", "--json"},
	} {
		t.Run(join(args), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := Run(context.Background(), args, &out, &stderr, staticService(service))
			if code != 0 || stderr.Len() != 0 {
				t.Fatalf("code=%d stderr=%s", code, &stderr)
			}
			var result struct {
				Data     state.Inspection `json:"data"`
				ExitCode int              `json:"exit_code"`
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.ExitCode != 0 || result.Data.Status != state.Absent {
				t.Fatalf("result=%+v", result)
			}
		})
	}
}

func TestStateCommandErrors(t *testing.T) {
	for _, args := range [][]string{
		{"state"},
		{"state", "bogus"},
		{"state", "show", "extra"},
	} {
		t.Run(join(args), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := Run(context.Background(), args, &out, &stderr, staticService(app.Service{}))
			if code != 2 || stderr.Len() == 0 {
				t.Fatalf("code=%d stderr=%s", code, &stderr)
			}
		})
	}
}

func TestAgentRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{
		{"agent", "--interval=0s"},
		{"agent", "--interval=-1s"},
		{"agent", "extra"},
	} {
		t.Run(join(args), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := Run(context.Background(), args, &out, &stderr, staticService(app.Service{}))
			if code != 2 || stderr.Len() == 0 {
				t.Fatalf("code=%d stderr=%s", code, &stderr)
			}
		})
	}
}

func TestAgentHelpDoesNotLoad(t *testing.T) {
	load := func(string, string) (app.Service, error) {
		t.Fatal("loader must not be called")
		return app.Service{}, nil
	}
	var out, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"agent", "--help"}, &out, &stderr, load); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, &stderr)
	}
}

func TestStateLoaderError(t *testing.T) {
	load := func(string, string) (app.Service, error) {
		return app.Service{}, fmt.Errorf("%w: boom", app.ErrConfig)
	}
	var out, stderr bytes.Buffer
	code := Run(context.Background(), []string{"state", "show", "--json"}, &out, &stderr, load)
	if code != 2 || stderr.Len() != 0 {
		t.Fatalf("code=%d stderr=%s", code, &stderr)
	}
}

type fakeRuntime struct {
	state      runtime.State
	stateErr   error
	generation string
	genOK      bool
	genErr     error
	stopped    int
}

func (f *fakeRuntime) Start(context.Context) error                  { return nil }
func (f *fakeRuntime) State(context.Context) (runtime.State, error) { return f.state, f.stateErr }
func (f *fakeRuntime) Signal(context.Context, runtime.Signal) error { return nil }
func (f *fakeRuntime) Wait(context.Context) (runtime.ExitStatus, error) {
	f.state = runtime.Stopped
	return runtime.ExitStatus{Known: true}, nil
}
func (f *fakeRuntime) Generation(context.Context) (string, bool, error) {
	return f.generation, f.genOK, f.genErr
}
func (f *fakeRuntime) Capabilities(context.Context) (minecraft.Capabilities, error) {
	return minecraft.Capabilities{Command: true}, nil
}
func (f *fakeRuntime) Command(_ context.Context, cmd string) error {
	if cmd == "stop" {
		f.stopped++
	}
	return nil
}

type plainRuntime struct {
	state runtime.State
}

func (r *plainRuntime) Start(context.Context) error                  { return nil }
func (r *plainRuntime) State(context.Context) (runtime.State, error) { return r.state, nil }
func (r *plainRuntime) Signal(context.Context, runtime.Signal) error { return nil }
func (r *plainRuntime) Wait(context.Context) (runtime.ExitStatus, error) {
	return runtime.ExitStatus{Known: true}, nil
}

func TestStatusJSONGeneration(t *testing.T) {
	t.Run("running exposes opaque generation", func(t *testing.T) {
		rt := &fakeRuntime{state: runtime.Running, generation: "opaque-gen-key", genOK: true}
		var out, stderr bytes.Buffer
		code := Run(context.Background(), []string{"status", "--json"}, &out, &stderr, staticService(app.Service{Runtime: rt}))
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("code=%d stderr=%s", code, &stderr)
		}
		var decoded struct {
			Data struct {
				Runtime map[string]any `json:"runtime"`
			} `json:"data"`
			ExitCode int `json:"exit_code"`
		}
		if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.ExitCode != 0 || decoded.Data.Runtime["state"] != "running" || decoded.Data.Runtime["generation"] != "opaque-gen-key" {
			t.Fatalf("stdout=%s", &out)
		}
	})

	for _, tc := range []struct {
		name string
		rt   runtime.Runtime
		want string
	}{
		{"stopped", &fakeRuntime{state: runtime.Stopped, generation: "stale", genOK: true}, "stopped"},
		{"unknown", &fakeRuntime{state: runtime.Unknown, generation: "stale", genOK: true}, "unknown"},
		{"non-generational", &plainRuntime{state: runtime.Running}, "running"},
		{"generation error", &fakeRuntime{state: runtime.Running, genErr: fmt.Errorf("read boot id")}, "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := Run(context.Background(), []string{"status", "--json"}, &out, &stderr, staticService(app.Service{Runtime: tc.rt}))
			if code != 0 || stderr.Len() != 0 {
				t.Fatalf("code=%d stderr=%s", code, &stderr)
			}
			var decoded struct {
				Data struct {
					Runtime map[string]any `json:"runtime"`
				} `json:"data"`
				ExitCode int `json:"exit_code"`
			}
			if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
				t.Fatal(err)
			}
			val, ok := decoded.Data.Runtime["generation"]
			if decoded.ExitCode != 0 || decoded.Data.Runtime["state"] != tc.want || !ok || val != nil {
				t.Fatalf("stdout=%s", &out)
			}
		})
	}
}

func TestStopIfGenerationCLI(t *testing.T) {
	t.Run("matching generation stops", func(t *testing.T) {
		rt := &fakeRuntime{state: runtime.Running, generation: "gen-1", genOK: true}
		var out, stderr bytes.Buffer
		code := Run(context.Background(), []string{"-s", "rail", "stop", "--if-generation", "gen-1", "--json"}, &out, &stderr, staticService(app.Service{Runtime: rt, Minecraft: rt}))
		if code != 0 || stderr.Len() != 0 || rt.stopped != 1 {
			t.Fatalf("code=%d stopped=%d stdout=%s stderr=%s", code, rt.stopped, &out, &stderr)
		}
	})

	t.Run("mismatched generation rejected", func(t *testing.T) {
		rt := &fakeRuntime{state: runtime.Running, generation: "gen-2", genOK: true}
		var out, stderr bytes.Buffer
		code := Run(context.Background(), []string{"stop", "-s", "rail", "--if-generation=gen-1", "--json"}, &out, &stderr, staticService(app.Service{Runtime: rt, Minecraft: rt}))
		if code != 1 || stderr.Len() != 0 || rt.stopped != 0 {
			t.Fatalf("code=%d stopped=%d stdout=%s stderr=%s", code, rt.stopped, &out, &stderr)
		}
		var res response
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 1 || res.Error == "" {
			t.Fatalf("response=%+v", res)
		}
	})

	t.Run("empty generation rejected before loader", func(t *testing.T) {
		load := func(string, string) (app.Service, error) {
			t.Fatal("loader must not be called for empty --if-generation")
			return app.Service{}, nil
		}
		for _, args := range [][]string{
			{"stop", "--if-generation", "", "--json"},
			{"stop", "--if-generation=", "--json"},
			{"-s", "rail", "stop", "--if-generation="},
		} {
			var out, stderr bytes.Buffer
			code := Run(context.Background(), args, &out, &stderr, load)
			if code != 2 {
				t.Fatalf("%v: code=%d stdout=%s stderr=%s", args, code, &out, &stderr)
			}
		}
	})

	t.Run("non-generational runtime rejected with exit 5", func(t *testing.T) {
		rt := &plainRuntime{state: runtime.Running}
		mc := &fakeRuntime{state: runtime.Running}
		var out, stderr bytes.Buffer
		code := Run(context.Background(), []string{"stop", "--if-generation", "gen-1", "--json"}, &out, &stderr, staticService(app.Service{Runtime: rt, Minecraft: mc}))
		if code != 5 || stderr.Len() != 0 || mc.stopped != 0 {
			t.Fatalf("code=%d stopped=%d stdout=%s stderr=%s", code, mc.stopped, &out, &stderr)
		}
	})
}

func join(args []string) string { b, _ := json.Marshal(args); return string(b) }
