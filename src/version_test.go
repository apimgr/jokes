package main

import "testing"

func TestBuildDateFromEpoch(t *testing.T) {
	tests := []struct {
		name  string
		epoch int64
		want  string
	}{
		{name: "unset", epoch: 0, want: "N/A"},
		{name: "negative", epoch: -1, want: "N/A"},
		{name: "UTC timestamp", epoch: 1765112713, want: "2025-12-07T13:05:13Z"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := buildDateFromEpoch(test.epoch); got != test.want {
				t.Fatalf("buildDateFromEpoch(%d) = %q, want %q", test.epoch, got, test.want)
			}
		})
	}
}

func TestBuildEpoch(t *testing.T) {
	previous := BuildEpoch
	t.Cleanup(func() { BuildEpoch = previous })

	for _, test := range []struct {
		value string
		want  int64
	}{
		{value: "1765112713", want: 1765112713},
		{value: "0", want: 0},
		{value: "invalid", want: 0},
	} {
		BuildEpoch = test.value
		if got := buildEpoch(); got != test.want {
			t.Errorf("buildEpoch() with %q = %d, want %d", test.value, got, test.want)
		}
	}
}
