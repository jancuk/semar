package smoke

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/jancuk/semar/internal/openapi"
)

const maxSynthMinLength = 256

// NegativeCase is a deliberately invalid payload derived from an operation's schema.
type NegativeCase struct {
	Label string
	Body  map[string]any
}

// SynthesizeBody constructs a minimal valid JSON object for an operation's request body.
// Returns nil when the operation declares no JSON request body.
func SynthesizeBody(op openapi.Operation) map[string]any {
	if !op.BodyKnown && len(op.Body) == 0 {
		return nil
	}
	body := map[string]any{}
	if len(op.Body) == 0 {
		return body
	}
	hasRequired := false
	for _, f := range op.Body {
		if f.Required {
			hasRequired = true
			break
		}
	}
	for _, f := range op.Body {
		if hasRequired && !f.Required {
			continue
		}
		body[f.Name] = synthFieldValue(f)
	}
	return body
}

// SynthesizeQuery fills required query parameters for an operation.
func SynthesizeQuery(op openapi.Operation) url.Values {
	q := url.Values{}
	for _, p := range op.Params {
		if p.In != "query" || !p.Required {
			continue
		}
		q.Set(p.Name, fmt.Sprint(synthValue(p.Type, p.Format, p.Enum, p.Limits)))
	}
	return q
}

// SynthesizeNegativeBodies returns targeted invalid payloads (missing required field,
// wrong type, invalid enum) for operations that declare 400 or 422.
func SynthesizeNegativeBodies(op openapi.Operation) []NegativeCase {
	if !op.Declares(400) && !op.Declares(422) {
		return nil
	}
	base := SynthesizeBody(op)
	if len(base) == 0 {
		return nil
	}
	var cases []NegativeCase

	// 1. Missing first required field.
	for _, f := range op.Body {
		if f.Required {
			m := cloneMap(base)
			delete(m, f.Name)
			cases = append(cases, NegativeCase{
				Label: "missing required field " + f.Name,
				Body:  m,
			})
			break
		}
	}

	// 2. Wrong type for first typed field.
	for _, f := range op.Body {
		if _, ok := base[f.Name]; !ok {
			continue
		}
		wrong, ok := wrongTypeValue(f.Type)
		if !ok {
			continue
		}
		m := cloneMap(base)
		m[f.Name] = wrong
		cases = append(cases, NegativeCase{
			Label: "wrong type for " + f.Name,
			Body:  m,
		})
		break
	}

	// 3. Invalid enum value for first enum field.
	for _, f := range op.Body {
		if len(f.Enum) == 0 {
			continue
		}
		m := cloneMap(base)
		m[f.Name] = "__smoke_invalid_enum__"
		cases = append(cases, NegativeCase{
			Label: "invalid enum for " + f.Name,
			Body:  m,
		})
		break
	}

	return cases
}

func synthFieldValue(f openapi.Field) any {
	return synthValue(f.Type, f.Format, f.Enum, f.Limits)
}

func synthValue(typ, format string, enum []string, lim openapi.Limits) any {
	if len(enum) > 0 {
		switch typ {
		case "integer":
			if n, err := strconv.Atoi(enum[0]); err == nil {
				return n
			}
		case "number":
			if f, err := strconv.ParseFloat(enum[0], 64); err == nil {
				return f
			}
		case "boolean":
			if b, err := strconv.ParseBool(enum[0]); err == nil {
				return b
			}
		}
		return enum[0]
	}
	switch typ {
	case "integer":
		v := 1
		if lim.Minimum != nil && float64(v) < *lim.Minimum {
			v = int(math.Ceil(*lim.Minimum))
		}
		if lim.Maximum != nil && float64(v) > *lim.Maximum {
			v = int(math.Floor(*lim.Maximum))
		}
		return v
	case "number":
		v := 1.0
		if lim.Minimum != nil && v < *lim.Minimum {
			v = *lim.Minimum
		}
		if lim.Maximum != nil && v > *lim.Maximum {
			v = *lim.Maximum
		}
		return v
	case "boolean":
		return true
	case "array":
		return []any{}
	case "object":
		return map[string]any{}
	default:
		return synthString(format, lim)
	}
}

func synthString(format string, lim openapi.Limits) string {
	var s string
	switch strings.ToLower(format) {
	case "uuid":
		s = "00000000-0000-4000-8000-000000000001"
	case "email":
		s = "smoke@example.com"
	case "date":
		s = "2026-01-01"
	case "date-time":
		s = "2026-01-01T00:00:00Z"
	case "uri", "url":
		s = "https://example.com/smoke"
	default:
		s = "smoke"
	}
	if lim.MinLength != nil {
		target := *lim.MinLength
		if target > maxSynthMinLength {
			target = maxSynthMinLength
		}
		if len(s) < target {
			s += strings.Repeat("a", target-len(s))
		}
	}
	if lim.MaxLength != nil && *lim.MaxLength >= 0 && len(s) > *lim.MaxLength {
		s = s[:*lim.MaxLength]
	}
	return s
}

func wrongTypeValue(typ string) (any, bool) {
	switch typ {
	case "string":
		return 12345, true
	case "integer", "number":
		return "not-a-number", true
	case "boolean":
		return "not-a-boolean", true
	case "array":
		return "not-an-array", true
	case "object":
		return "not-an-object", true
	default:
		return nil, false
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
