package core

import (
	"context"
	"encoding/json"
)

// FormatStringTokenForLog formats a StringToken as a plain string for structured logging
// so unresolved resource references do not serialize as JSON objects alongside string literals.
func FormatStringTokenForLog(ctx context.Context, token StringToken) string {
	if token == nil {
		return ""
	}
	if resolved, err := token.Resolve(ctx); err == nil {
		return resolved
	}
	raw, err := json.Marshal(token)
	if err != nil {
		return ""
	}
	var ref struct {
		Ref string `json:"$ref"`
	}
	if err := json.Unmarshal(raw, &ref); err == nil && ref.Ref != "" {
		return ref.Ref
	}
	return string(raw)
}

// FormatStringTokensForLog formats a slice of StringTokens into plain strings for structured logging.
func FormatStringTokensForLog(ctx context.Context, tokens []StringToken) []string {
	formatted := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if token == nil {
			continue
		}
		formatted = append(formatted, FormatStringTokenForLog(ctx, token))
	}
	return formatted
}
