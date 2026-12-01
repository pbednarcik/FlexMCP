package headervalue

import "testing"

func TestIsPlain(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true},
		{"us-east-1", true},
		{"us west\t1", true},
		{" ~!\"#", true},
		{"=?base64?Y2Fmw6k=?=", true},
		{"café", false},
		{"東京", false},
		{"a\x7fb", false},
		{"a\x00b", false},
		{"a\x1fb", false},
		{"a\rb", false},
		{"a\nb", false},
		{"\xff", false},
	} {
		if got := IsPlain(tc.value); got != tc.want {
			t.Errorf("IsPlain(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}
