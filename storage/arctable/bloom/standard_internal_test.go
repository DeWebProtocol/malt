package bloom

import "testing"

func TestMurmur3Sum32KnownVectors(t *testing.T) {
	for _, test := range []struct {
		input string
		want  uint32
	}{
		{input: "", want: 0x00000000},
		{input: "hello", want: 0x248bfa47},
		{input: "foo", want: 0xf6a5c420},
	} {
		if got := murmur3Sum32([]byte(test.input), 0); got != test.want {
			t.Fatalf("murmur3Sum32(%q, 0) = %#08x, want %#08x", test.input, got, test.want)
		}
	}
}
