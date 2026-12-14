package shell

import (
	"encoding/json/v2"
	"testing"
)

func TestNativeArgumentsPreserveNumbers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{NameBash, `{"restart":true}`},
		{NameShell, `{"commands":["pwd"],"max_output_length":null,"timeout_ms":9007199254740993}`},
		{NameLocalShell, `{"command":["printf","","$HOME"],"env":{},"timeout_ms":9007199254740993,"type":"exec"}`},
	} {
		action, err := Action(tc.name, tc.input)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(action, json.Deterministic(true))
		if err != nil || string(data) != tc.input {
			t.Fatalf("arguments changed: %s (%v)", data, err)
		}
	}
}
