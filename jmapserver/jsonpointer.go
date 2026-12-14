package jmapserver

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var errPointer = errors.New("json pointer evaluation")

// evaluatePointer evaluates a JSON Pointer (RFC 6901) on v, with the JMAP
// extension of "*" for mapping over arrays, flattening results that are arrays.
// ../rfc/8620:1278 ../rfc/6901:133
//
// v must be decoded JSON: map[string]any, []any, string, json.Number, bool or nil.
func evaluatePointer(v any, pointer string) (any, error) {
	// Empty pointer references the whole document. Otherwise, each token starts with
	// a slash. ../rfc/6901:119
	if pointer == "" {
		return v, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("%w: pointer must be empty or start with a slash", errPointer)
	}
	tokens := strings.Split(pointer[1:], "/")
	for i, t := range tokens {
		var err error
		tokens[i], err = unescapePointerToken(t)
		if err != nil {
			return nil, err
		}
	}
	return evaluateTokens(v, tokens)
}

// unescapePointerToken replaces "~1" with "/" and "~0" with "~", in a single pass
// so "~01" becomes "~1". ../rfc/6901:140
func unescapePointerToken(t string) (string, error) {
	if !strings.Contains(t, "~") {
		return t, nil
	}
	var b strings.Builder
	for i := 0; i < len(t); i++ {
		if t[i] != '~' {
			b.WriteByte(t[i])
			continue
		}
		if i+1 >= len(t) || (t[i+1] != '0' && t[i+1] != '1') {
			return "", fmt.Errorf("%w: bad escape in token %q", errPointer, t)
		}
		if t[i+1] == '0' {
			b.WriteByte('~')
		} else {
			b.WriteByte('/')
		}
		i++
	}
	return b.String(), nil
}

func evaluateTokens(v any, tokens []string) (any, error) {
	if len(tokens) == 0 {
		return v, nil
	}
	t := tokens[0]
	switch x := v.(type) {
	case map[string]any:
		nv, ok := x[t]
		if !ok {
			return nil, fmt.Errorf("%w: no member %q", errPointer, t)
		}
		return evaluateTokens(nv, tokens[1:])

	case []any:
		if t == "*" {
			// Apply remaining tokens to each element, flattening arrays. ../rfc/8620:1278
			l := []any{}
			for _, e := range x {
				r, err := evaluateTokens(e, tokens[1:])
				if err != nil {
					return nil, err
				}
				if rl, ok := r.([]any); ok {
					l = append(l, rl...)
				} else {
					l = append(l, r)
				}
			}
			return l, nil
		}

		// Index, "0" or digits without leading zero. "-" is the nonexistent element
		// after the last, always an error for us. ../rfc/6901:175 ../rfc/6901:189
		if t == "" || len(t) > 1 && t[0] == '0' || strings.Trim(t, "0123456789") != "" {
			return nil, fmt.Errorf("%w: invalid array index %q", errPointer, t)
		}
		index, err := strconv.ParseUint(t, 10, 31)
		if err != nil || int(index) >= len(x) {
			return nil, fmt.Errorf("%w: array index %q out of range", errPointer, t)
		}
		return evaluateTokens(x[index], tokens[1:])

	default:
		return nil, fmt.Errorf("%w: cannot apply token %q to non-object non-array", errPointer, t)
	}
}
