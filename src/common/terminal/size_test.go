package terminal

import "testing"

func TestCalculateModeUsesBothDimensions(t *testing.T) {
	tests := []struct {
		cols, rows int
		want       SizeMode
	}{
		{39, 24, SizeModeMicro},
		{80, 9, SizeModeMicro},
		{40, 16, SizeModeMinimal},
		{60, 23, SizeModeCompact},
		{80, 24, SizeModeStandard},
		{120, 40, SizeModeWide},
		{200, 60, SizeModeUltrawide},
		{400, 80, SizeModeMassive},
	}
	for _, test := range tests {
		if got := ModeForSize(test.cols, test.rows); got != test.want {
			t.Errorf("ModeForSize(%d, %d) = %v, want %v", test.cols, test.rows, got, test.want)
		}
	}
}
