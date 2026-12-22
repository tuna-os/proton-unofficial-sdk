package protonsdk

import "testing"

func TestDecodeStrictAcceptsExactlyOneObject(t *testing.T) {
	tests := map[string]struct {
		in   string
		want bool
	}{
		"object":              {`{}`, true},
		"trailing whitespace": {`{} `, true},
		"extra brace":         {`{}}`, false},
		"extra bracket":       {`{}]`, false},
		"second object":       {`{} {}`, false},
		"trailing letter":     {`{}x`, false},
		"unknown field":       {`{"unknown":1}`, false},
		"empty":               {``, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var params struct{ envelopeFields }
			if got := decodeStrict([]byte(tc.in), &params); got != tc.want {
				t.Fatalf("decodeStrict(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
