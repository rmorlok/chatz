// Package agent defines the demo assistant and the text stream consumed
// by a model activity. The conversation workflow owns scheduling and retries.
package agent

import "errors"

// Assistant is the only agent enabled for the demo.
const Assistant = "assistant"

// ErrVersionUnavailable is a suspension reason safe to show to an operator.
// Keep the original Ref so the task can resume once the definition is restored.
var ErrVersionUnavailable = errors.New("task suspended because its agent or prompt version is unavailable")

// Ref identifies an immutable agent definition. This is all the workflow
// needs to retain across runs. The prompt itself stays in the worker.
type Ref struct {
	Name    string
	Version string
}

// spec fixes the choices affecting model input for one agent version.
// New behavior gets a new version, even if only the prompt has changed.
type spec struct {
	promptVersion string
	model         string
	contextTokens int
	outputTokens  int
	maxMessages   int
}

// registry is populated in Go at build time. Keep previous versions and
// their prompts here for unfinished tasks when advancing the current version.
type registry struct {
	current  map[string]string
	versions map[Ref]spec
	prompts  map[string]string
}

var agents = registry{
	current: map[string]string{Assistant: "v1"},
	versions: map[Ref]spec{
		{Name: Assistant, Version: "v1"}: {
			promptVersion: "assistant.v1",
			model:         "gpt-6-luna",
			contextTokens: 32768,
			outputTokens:  4096,
			maxMessages:   129, // Up to 64 earlier exchanges and the current input.
		},
	},
	prompts: map[string]string{
		"assistant.v1": "You are the Chatz assistant. Answer in text using only this conversation. You have no tools or access to connected services.",
	},
}

// Definition is a resolved copy of one agent version and its system prompt.
// All fields are private values so a caller cannot mutate the registry.
type Definition struct {
	ref    Ref
	spec   spec
	system string
}

// Ref returns the version to pin when creating a task.
func (d Definition) Ref() Ref { return d.ref }

// PromptVersion identifies the system prompt without exposing its text.
func (d Definition) PromptVersion() string { return d.spec.promptVersion }

// Current selects an agent for a new task. Save its Ref before dispatching.
func Current(name string) (Definition, error) {
	return Resolve(Ref{Name: name, Version: agents.current[name]})
}

// Resolve restores a pinned task on resume or retry. Never silently switch
// an existing task to the version currently used for new tasks.
func Resolve(ref Ref) (Definition, error) {
	return agents.resolve(ref)
}

// resolve requires both entries. A worker missing either part cannot
// reconstruct the model call the task was authorized to run.
func (r registry) resolve(ref Ref) (Definition, error) {
	s, ok := r.versions[ref]
	if !ok {
		return Definition{}, ErrVersionUnavailable
	}
	prompt, ok := r.prompts[s.promptVersion]
	if !ok {
		return Definition{}, ErrVersionUnavailable
	}
	return Definition{ref: ref, spec: s, system: prompt}, nil
}
