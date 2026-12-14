package toolid

import (
	"slices"
	"strconv"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// Sanitize maps a cross-provider tool ID onto the ^[a-zA-Z0-9_-]{1,max}$
// pattern Anthropic (max 128) and Bedrock (max 64) require. Signature-packed
// "id::name::sig" composites are cut at the first "::"; remaining invalid
// runes become '_'.
func Sanitize(value string, max int) string {
	if index := strings.Index(value, "::"); index > 0 {
		value = value[:index]
	}

	value = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, value)

	if len(value) > max {
		value = value[:max]
	}

	return value
}

// Messages assigns one wire ID per distinct client ID for this request.
// Punctuation, truncation or packed signatures can otherwise collapse two
// calls onto one result. Leave the caller's history intact for retries.
func Messages(messages []provider.Message, limit int) []provider.Message {
	ids := make(map[string]string)
	used := make(map[string]int)
	wireID := func(raw string) string {
		if id, ok := ids[raw]; ok {
			return id
		}
		base := Sanitize(raw, limit)
		id := base
		for used[id] > 0 {
			used[base]++
			suffix := "_" + strconv.Itoa(used[base])
			id = base[:min(len(base), limit-len(suffix))] + suffix
		}
		used[id], ids[raw] = 1, id
		return id
	}

	var result []provider.Message
	for i, m := range messages {
		cloned := false
		for j, part := range m.Content {
			if call := part.ToolCall; call != nil {
				id := wireID(call.ID)
				if id == call.ID {
					continue
				}
				part.ToolCall = new(*call)
				part.ToolCall.ID = id
			} else if res := part.ToolResult; res != nil {
				id := wireID(res.ID)
				if id == res.ID {
					continue
				}
				part.ToolResult = new(*res)
				part.ToolResult.ID = id
			} else {
				continue
			}
			if result == nil {
				result = slices.Clone(messages)
			}
			if !cloned {
				result[i].Content = slices.Clone(m.Content)
				cloned = true
			}
			result[i].Content[j] = part
		}
	}
	if result == nil {
		return messages
	}
	return result
}
