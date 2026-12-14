package toolid

import (
	"encoding/base64"
	"encoding/json/v2"
	"strings"
)

// SearchID carries Gemini's paired replay signatures through Messages and
// Responses. Neither API has a field for signatures on hosted search items.
// Only signatures and the original ID travel here, never the tool catalog.
type SearchID struct {
	ID     string
	Call   string
	Result string
	Realm  string `json:",omitzero"`
}

const searchPrefix = "wmts_"

func (id SearchID) Encode() string {
	if id.ID == "" || id.Call == "" || id.Result == "" {
		return id.ID
	}
	data, err := json.Marshal(id)
	if err != nil {
		return id.ID
	}
	return searchPrefix + base64.RawURLEncoding.EncodeToString(data)
}

func ParseSearchID(value string) (SearchID, bool) {
	raw, ok := strings.CutPrefix(value, searchPrefix)
	if !ok {
		return SearchID{}, false
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	var id SearchID
	if err != nil || json.Unmarshal(data, &id) != nil || id.ID == "" || id.Call == "" || id.Result == "" {
		return SearchID{}, false
	}
	return id, true
}
