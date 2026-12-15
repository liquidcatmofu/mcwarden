package app

import (
	"context"
	"fmt"

	"github.com/liquidcatmofu/mcwarden/internal/minecraft"
	"github.com/liquidcatmofu/mcwarden/internal/runtime"
)

type RuntimeStatus struct {
	State      runtime.State `json:"state"`
	Generation *string       `json:"generation"`
}

type MinecraftStatus struct {
	State        minecraft.State         `json:"state"`
	Capabilities *minecraft.Capabilities `json:"capabilities"`
	Error        string                  `json:"error,omitempty"`
}

type Status struct {
	Runtime   RuntimeStatus   `json:"runtime"`
	Minecraft MinecraftStatus `json:"minecraft"`
}

// Status preserves runtime information when optional Minecraft control,
// readiness observation, or generation retrieval fails. Failure to determine
// the runtime state is an error, not a healthy empty status. Generation is
// retrieved after Runtime.State establishes liveness and ownership, does not
// depend on a readiness observer, and is shared with readiness observation.
// Capabilities compose command support from the Control transport and
// readiness support from the generation-scoped observer; neither is inferred
// from the other.
func (s Service) Status(ctx context.Context) (Status, error) {
	status := Status{Runtime: RuntimeStatus{State: runtime.Unknown}, Minecraft: MinecraftStatus{State: minecraft.Unknown}}
	if err := ctx.Err(); err != nil {
		return status, err
	}
	if s.Runtime == nil {
		return status, ErrUnsupported
	}
	state, err := s.Runtime.State(ctx)
	if err != nil {
		return status, fmt.Errorf("runtime state: %w", err)
	}
	status.Runtime.State = state
	if state == runtime.Stopped {
		status.Minecraft.State = minecraft.Stopped
	}

	var generation string
	var hasGeneration bool
	var generationErr error
	if state == runtime.Running {
		generation, hasGeneration, generationErr = s.generation(ctx)
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		if generationErr == nil && hasGeneration && generation != "" {
			key := generation
			status.Runtime.Generation = &key
		} else {
			hasGeneration = false
		}
	}

	var caps minecraft.Capabilities
	haveCaps := false
	if s.Minecraft != nil {
		controlCaps, err := s.Minecraft.Capabilities(ctx)
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		if err != nil {
			status.Minecraft.Error = err.Error()
		} else {
			caps = controlCaps
			haveCaps = true
		}
	}
	if s.Observer != nil {
		caps.Readiness = true
		haveCaps = true
	}
	if haveCaps {
		caps.Readiness = s.Observer != nil
		status.Minecraft.Capabilities = &caps
	} else if s.Minecraft == nil {
		status.Minecraft.Error = ErrUnsupported.Error()
		return status, nil
	}
	if s.Observer != nil && state == runtime.Running {
		if generationErr != nil {
			status.Minecraft.Error = generationErr.Error()
		} else if hasGeneration {
			observed, err := s.Observer.State(ctx, generation)
			if ctx.Err() != nil {
				return status, ctx.Err()
			}
			if err != nil {
				status.Minecraft.Error = err.Error()
			} else {
				status.Minecraft.State = observed
			}
		}
	}
	return status, nil
}
