package shell

import (
	"encoding/json/v2"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestRejectInvalidAction(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{NameShell, `{"commands":[]}`},
		{NameShell, `{"commands":["one", 7]}`},
		{NameShell, `{"commands":["one"],"timeout_ms":1.5}`},
		{NameShell, `{"command":["bash","-c","pwd"]}`},
		{NameLocalShell, `{"command":"pwd"}`},
		{NameLocalShell, `{"command":["x"],"type":"other"}`},
		{NameLocalShell, `{"command":["x"],"env":{"key":1}}`},
		{NameLocalShell, `{"command":["x"],"commands":["y"]}`},
		{NameBash, `{"command":["printf","$HOME"]}`},
		{NameBash, `{"commands":["one","two"]}`},
		{NameBash, `{"restart":false}`},
		{NameBash, `{"restart":true,"command":"pwd"}`},
		{NameBash, `{}`},
	} {
		if _, err := Action(tc.name, tc.args); err == nil {
			t.Errorf("%s accepted %s", tc.name, tc.args)
		}
	}
}

// Every optional field of the three actions is nullable. The model sees the
// function arguments without nulls, the client the documented action.
func TestNullMeansAbsent(t *testing.T) {
	for _, tc := range []struct{ name, args, function, client string }{
		{NameBash, `{"command":"pwd","restart":null}`, `{"command":"pwd"}`, `{"command":"pwd"}`},
		{NameBash, `{"command":null,"restart":true}`, `{"restart":true}`, `{"restart":true}`},
		{NameShell, `{"commands":["pwd"],"timeout_ms":null}`, `{"commands":["pwd"]}`, `{"commands":["pwd"],"max_output_length":null,"timeout_ms":null}`},
		{NameShell, `{"max_output_length":4096,"commands":["pwd"]}`, `{"commands":["pwd"],"max_output_length":4096}`, `{"commands":["pwd"],"max_output_length":4096,"timeout_ms":null}`},
		{NameLocalShell, `{"command":["pwd"],"env":null,"user":null}`, `{"command":["pwd"],"type":"exec"}`, `{"command":["pwd"],"env":{},"type":"exec"}`},
	} {
		if got := Normalize(tc.name, tc.args); got != tc.function {
			t.Errorf("%s %s: function arguments %s, want %s", tc.name, tc.args, got, tc.function)
		}
		action, err := Action(tc.name, tc.args)
		if data, _ := json.Marshal(action); err != nil || string(data) != tc.client {
			t.Errorf("%s %s: client action %s (%v), want %s", tc.name, tc.args, data, err, tc.client)
		}
	}
}

func TestFunctionTool(t *testing.T) {
	for _, name := range []string{NameBash, NameShell, NameLocalShell} {
		tool := FunctionTool(provider.Tool{Kind: provider.ToolKindShell, Name: name})

		if tool.Kind != provider.ToolKindFunction || tool.Name != name {
			t.Fatalf("%s tool: %+v", name, tool)
		}
		if tool.Description == "" || tool.Parameters == nil || tool.Strict == nil || *tool.Strict {
			t.Fatalf("%s tool missing description or schema", name)
		}
	}
}

func schemaProperties(t *testing.T, params map[string]any) map[string]any {
	t.Helper()

	props, _ := params["properties"].(map[string]any)

	if len(props) == 0 {
		t.Fatal("schema has no properties")
	}

	return props
}

func requireProperties(t *testing.T, params map[string]any, want ...string) {
	t.Helper()

	props := schemaProperties(t, params)

	for _, name := range want {
		if _, ok := props[name]; !ok {
			t.Errorf("schema is missing the %q property (have %v)", name, keysOf(props))
		}
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// The emulated schema has to advertise every field of the native action, or
// the model cannot express something the client's tool supports.
// Sources: ResponseInputItemShellCallAction and
// ResponseInputItemLocalShellCallAction (exec), openai-go v3.
func TestFunctionToolCoversNativeShellAction(t *testing.T) {
	tool := FunctionTool(provider.Tool{Kind: provider.ToolKindShell, Name: NameShell})

	requireProperties(t, tool.Parameters, "commands", "timeout_ms", "max_output_length")

	required, _ := tool.Parameters["required"].([]string)

	if len(required) != 1 || required[0] != "commands" {
		t.Errorf("expected only commands to be required, got %v", required)
	}
}

func TestFunctionToolCoversNativeLocalShellAction(t *testing.T) {
	tool := FunctionTool(provider.Tool{Kind: provider.ToolKindShell, Name: NameLocalShell})

	requireProperties(t, tool.Parameters, "command", "timeout_ms", "working_directory", "env", "user")
}

// Anthropic's bash tool takes command and restart only.
func TestFunctionToolCoversNativeBashAction(t *testing.T) {
	tool := FunctionTool(provider.Tool{Kind: provider.ToolKindShell, Name: NameBash})

	requireProperties(t, tool.Parameters, "command", "restart")

	if props := schemaProperties(t, tool.Parameters); len(props) != 2 {
		t.Errorf("bash schema should carry exactly command and restart, got %v", keysOf(props))
	}
}
