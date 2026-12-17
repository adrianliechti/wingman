// Package shell describes client-executed command tools as JSON functions.
// A command string, a list of commands and an argv have different semantics.
// Never join or reinterpret one as another.
package shell

import (
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
)

const (
	NameBash       = "bash"
	NameShell      = "shell"
	NameLocalShell = "local_shell"
)

// The documented actions. Every optional field is nullable, and null decodes
// as absent. Marshaled as is, an action is what the client receives: a
// shell_call action names both limits even when they are null, and a
// local_shell_call action always has an environment.
type bashAction struct {
	Command string `json:"command,omitzero"`
	Restart bool   `json:"restart,omitzero"`
}

type shellAction struct {
	Commands        []string `json:"commands"`
	MaxOutputLength *int64   `json:"max_output_length"`
	TimeoutMS       *int64   `json:"timeout_ms"`
}

type localShellAction struct {
	Command          []string          `json:"command"`
	Env              map[string]string `json:"env"`
	TimeoutMS        *int64            `json:"timeout_ms,omitzero"`
	Type             string            `json:"type"`
	User             *string           `json:"user,omitzero"`
	WorkingDirectory *string           `json:"working_directory,omitzero"`
}

// Action checks the completed function arguments before a client can dispatch
// them and returns the client action. Keep argv entries (including empty
// arguments) and JSON integers exact.
func Action(name, args string) (any, error) {
	decode := func(action any) error {
		if json.Unmarshal([]byte(args), action, json.RejectUnknownMembers(true)) != nil {
			return provider.InvalidResponse("invalid shell arguments")
		}
		return nil
	}
	blank := func(arg string) bool { return strings.TrimSpace(arg) == "" }
	negative := func(limit *int64) bool { return limit != nil && *limit < 0 }
	switch name {
	case NameBash:
		var action bashAction
		if err := decode(&action); err != nil {
			return nil, err
		}
		if action.Restart != (action.Command == "") || !action.Restart && blank(action.Command) {
			return nil, provider.InvalidResponse("expected a bash command or restart")
		}
		return action, nil
	case NameShell:
		var action shellAction
		if err := decode(&action); err != nil {
			return nil, err
		}
		if len(action.Commands) == 0 || slices.ContainsFunc(action.Commands, blank) {
			return nil, provider.InvalidResponse("invalid shell command")
		}
		if negative(action.TimeoutMS) || negative(action.MaxOutputLength) {
			return nil, provider.InvalidResponse("invalid shell limit")
		}
		return action, nil
	case NameLocalShell:
		var action localShellAction
		if err := decode(&action); err != nil {
			return nil, err
		}
		if action.Type != "" && action.Type != "exec" {
			return nil, provider.InvalidResponse("invalid local_shell action type")
		}
		if len(action.Command) == 0 || blank(action.Command[0]) {
			return nil, provider.InvalidResponse("invalid shell command")
		}
		if negative(action.TimeoutMS) {
			return nil, provider.InvalidResponse("invalid shell limit")
		}
		action.Type = "exec"
		return action, nil
	}
	return nil, provider.InvalidResponse("unknown shell tool")
}

// Normalize returns the function arguments, or args unchanged if Action
// rejects them. They omit nulls, because a model imitates the nulls in its
// history, even as the string "null".
func Normalize(name, args string) string {
	action, err := Action(name, args)
	if err != nil {
		return args
	}
	data, err := json.Marshal(action, json.OmitZeroStructFields(true))
	if err != nil {
		return args
	}
	return string(data)
}

// FunctionTool keeps optional parameters optional even on strict-by-default APIs.
func FunctionTool(t provider.Tool) provider.Tool {
	fn := function(t.Name)
	fn.Strict = new(false)
	fn.Async, fn.Deferred, fn.InputScoped = t.Async, t.Deferred, t.InputScoped
	return fn
}

func function(name string) provider.Tool {
	switch name {
	case NameShell:
		return provider.Tool{
			Name:        NameShell,
			Description: shellDescription,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"commands": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Shell commands to run in order.",
					},
					"timeout_ms": map[string]any{
						"type":        "integer",
						"description": "Maximum wall-clock time in milliseconds.",
					},
					"max_output_length": map[string]any{
						"type":        "integer",
						"description": "Maximum number of UTF-8 characters to capture from combined stdout and stderr.",
					},
				},
				"required": []string{"commands"},
			},
		}

	case NameLocalShell:
		return provider.Tool{
			Name:        NameLocalShell,
			Description: "Execute one program with an exact argv in the workspace.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"type": map[string]any{"type": "string", "enum": []string{"exec"}},
					"command": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "The command to run as an argv list, e.g. [\"bash\", \"-lc\", \"ls -la\"].",
					},
					"timeout_ms": map[string]any{
						"type":        "integer",
						"description": "Maximum wall-clock time in milliseconds.",
					},
					"working_directory": map[string]any{
						"type":        "string",
						"description": "Directory to run the command in.",
					},
					"env": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
						"description":          "Environment variables to set for the command.",
					},
					"user": map[string]any{
						"type":        "string",
						"description": "User to run the command as.",
					},
				},
				"required": []string{"command"},
			},
		}
	}

	return provider.Tool{
		Name:        NameBash,
		Description: bashDescription,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "The shell command to run.",
				},
				"restart": map[string]any{
					"type":        "boolean",
					"description": "Restart the shell session instead of running a command.",
				},
			},
		},
	}
}

const bashDescription = `Run commands in a persistent bash session. ` +
	`State (working directory, environment variables) carries over between calls. ` +
	`Supply command to run it, or supply only restart=true to reset the session.`

const shellDescription = `Run shell commands in the workspace and return their combined stdout and stderr output.`
