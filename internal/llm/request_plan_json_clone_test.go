package llm

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

type requestJSONCustomValue struct{}

func (requestJSONCustomValue) MarshalJSON() ([]byte, error) {
	return []byte(`{"number": 12345678901234567890, "array": [null]}`), nil
}

func TestCloneGenerationOptionsMatchesJSONNormalization(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["cycle"] = cyclic
	var nested any = "leaf"
	for range 100 {
		nested = []any{nested}
	}
	fixtures := map[string]any{
		"canonical":           map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"nullable": false, "enum": []any{"🔧<&", nil, float64(1e-9), 9007199254740993}}}},
		"invalid UTF-8":       map[string]any{"value": "a\xffb", "\xff": 2, "\xfe": 1},
		"nonfinite":           map[string]any{"minimum": math.Inf(1)},
		"custom":              map[string]any{"value": requestJSONCustomValue{}, "bytes": []byte("input")},
		"raw":                 json.RawMessage(`{"n": 0.000, "x": 1e+08}`),
		"valid json.Number":   []any{json.Number("0.1"), json.Number("-0"), json.Number(""), json.Number("12345678901234567890")},
		"invalid json.Number": json.Number("0001"),
		"empty":               []any{[]any{}, []string{}, map[string]any{}, nil},
		"nil containers":      []any{[]any(nil), []string(nil), map[string]any(nil), nil},
		"cycles":              cyclic,
		"deep":                nested,
	}
	for name, fixture := range fixtures {
		t.Run(name, func(t *testing.T) {
			encoded, legacyErr := json.Marshal(fixture)
			var want any
			if legacyErr == nil {
				decoder := json.NewDecoder(bytes.NewReader(encoded))
				decoder.UseNumber()
				legacyErr = decoder.Decode(&want)
			}
			snapshot, err := MaterializeGenerationOptions(WithTools([]ToolDefinition{{Name: "fixture", Parameters: fixture}}))
			if legacyErr != nil {
				require.ErrorIs(t, err, ErrGenerationOptionsUnsupported)
			} else {
				require.NoError(t, err)
				require.Equal(t, want, snapshot.Tools[0].Parameters)
			}
		})
	}
}
