package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPinnedDefinition exercises both new-task selection and recovery by
// exact version after a deployment changes the default.
func TestPinnedDefinition(t *testing.T) {
	current, err := Current(Assistant)
	require.NoError(t, err)
	pinned := current.Ref()
	require.Equal(t, Ref{Name: Assistant, Version: "v1"}, pinned)
	require.Equal(t, "assistant.v1", current.PromptVersion())
	resumed, err := Resolve(pinned)
	require.NoError(t, err)
	require.Equal(t, current, resumed)

	// Model a newer release without mutating the process-wide registry.
	next := Ref{Name: Assistant, Version: "v2"}
	updated := current.spec
	updated.promptVersion = "assistant.v2"
	updated.outputTokens++
	release := registry{
		current:  map[string]string{Assistant: next.Version},
		versions: map[Ref]spec{pinned: current.spec, next: updated},
		prompts:  map[string]string{current.PromptVersion(): current.system, updated.promptVersion: "A different prompt."},
	}

	// New tasks can adopt different instructions and output limits while
	// retries of unfinished tasks still see the original ones.
	fresh, err := release.resolve(Ref{Name: Assistant, Version: release.current[Assistant]})
	require.NoError(t, err)
	require.NotEqual(t, current.system, fresh.system)
	require.NotEqual(t, current.spec.outputTokens, fresh.spec.outputTokens)
	recovered, err := release.resolve(pinned)
	require.NoError(t, err)
	require.Equal(t, current, recovered)

	// An incomplete deployment cannot substitute the newer prompt.
	delete(release.prompts, current.PromptVersion())
	_, err = release.resolve(pinned)
	require.ErrorIs(t, err, ErrVersionUnavailable)
}

// TestMissingVersionSuspends ensures a missing or empty pin never selects
// the current agent or discloses caller-supplied values in the diagnostic.
func TestMissingVersionSuspends(t *testing.T) {
	_, err := Current("private")
	require.ErrorIs(t, err, ErrVersionUnavailable)
	for _, ref := range []Ref{{Name: Assistant}, {Name: Assistant, Version: "private"}, {Name: "private", Version: "v1"}} {
		d, err := Resolve(ref)
		require.ErrorIs(t, err, ErrVersionUnavailable)
		require.NotContains(t, err.Error(), "private")
		require.Zero(t, d)
	}
}
