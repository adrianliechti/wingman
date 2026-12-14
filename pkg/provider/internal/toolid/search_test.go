package toolid

import "testing"

func TestSearchID(t *testing.T) {
	id := SearchID{ID: "call_1", Call: "call-signature", Result: "result-signature", Realm: "gemini"}
	encoded := id.Encode()
	if got, ok := ParseSearchID(encoded); !ok || got != id {
		t.Fatalf("ParseSearchID(%q) = %+v, %t", encoded, got, ok)
	}
	// Only the scoped completer may decide whether the signatures replay.
	if got := StripSignature(encoded); got != encoded {
		t.Fatalf("StripSignature dropped realm-scoped signatures: %q", got)
	}
	if got := (SearchID{ID: "call_1", Call: "call-signature"}).Encode(); got != "call_1" {
		t.Fatalf("an unsigned search must keep its plain ID, got %q", got)
	}
	for _, value := range []string{"call_1", "wmts_", "wmts_%%%", "wmts_e30"} {
		if id, ok := ParseSearchID(value); ok {
			t.Errorf("ParseSearchID(%q) = %+v", value, id)
		}
	}
}
