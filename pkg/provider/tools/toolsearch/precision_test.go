package toolsearch

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestCatalogSchemaNumbers(t *testing.T) {
	const schema = `{"enum":[9007199254740993,1.234567890123456789,1e400,null]}`
	for _, payload := range []string{
		`[{"type":"function","name":"lookup","parameters":` + schema + `}]`,
		`[{"type":"namespace","name":"project","tools":[{"type":"function","name":"lookup","parameters":` + schema + `}]}]`,
	} {
		tools := provider.FlattenTools(Tools([]byte(payload)))
		if len(tools) != 1 {
			t.Fatalf("missing tool: %s", payload)
		}
		data, err := json.Marshal(tools[0].Parameters, json.Deterministic(true))
		if err != nil || string(data) != schema {
			t.Fatalf("schema changed: %s (%v)", data, err)
		}
	}
	payload := []byte(`[{"type":"function","name":"lookup","parameters":` + schema + `}]`)
	data, err := Payload(Tools(payload))
	if err != nil {
		t.Fatal(err)
	}
	var items []struct {
		Parameters jsontext.Value `json:"parameters"`
	}
	if err := json.Unmarshal(data, &items); err != nil || string(items[0].Parameters) != schema {
		t.Fatalf("payload lost schema numbers: %s %v", data, err)
	}
	if got := Tools(append(payload, []byte(`[]`)...)); got != nil {
		t.Fatal("accepted trailing JSON")
	}
}
