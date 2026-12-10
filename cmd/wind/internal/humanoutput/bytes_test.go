package humanoutput

import (
	"math"
	"testing"
)

func TestFormatBytesUsesBinaryBaseWithConsumerUnits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value uint64
		want  string
	}{
		{0, "0 B"}, {512, "512 B"}, {1_023, "1023 B"},
		{1_024, "1.0 KB"}, {1_280, "1.3 KB"}, {1_536, "1.5 KB"},
		{1_572_864, "1.5 MB"}, {12 * binaryMega, "12.0 MB"},
		{1_079_110_533, "1.00 GB"}, {1_079_110_534, "1.01 GB"},
		{10 * binaryGiga, "10.00 GB"},
		{1_048_524, "1023.9 KB"}, {1_048_525, "1.0 MB"}, {1_048_575, "1.0 MB"}, {1_048_576, "1.0 MB"},
		{1_073_689_395, "1023.9 MB"}, {1_073_689_396, "1.00 GB"}, {1_073_741_824, "1.00 GB"},
		{1_099_506_259_066, "1023.99 GB"}, {1_099_506_259_067, "1.00 TB"}, {1_099_511_627_776, "1.00 TB"},
		{math.MaxUint64, "16777216.00 TB"},
	}
	for _, test := range tests {
		if got := FormatBytes(test.value); got != test.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestFormatBytesFloorNeverExceedsActualValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value uint64
		want  string
	}{
		{0, "0 B"}, {1_023, "1023 B"}, {1_024, "1.0 KB"},
		{1_048_575, "1023.9 KB"}, {1_048_576, "1.0 MB"},
		{1_073_741_823, "1023.9 MB"}, {1_073_741_824, "1.00 GB"},
		{1_500_000_000, "1.39 GB"},
		{10*binaryGiga - 1, "9.99 GB"}, {10 * binaryGiga, "10.00 GB"},
		{1_099_511_627_775, "1023.99 GB"}, {1_099_511_627_776, "1.00 TB"},
		{math.MaxUint64, "16777215.99 TB"},
	}
	for _, test := range tests {
		if got := formatBytesFloor(test.value); got != test.want {
			t.Errorf("formatBytesFloor(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestFormatBytesCompactFloorTrimsTrailingZerosWithoutRoundingUp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value uint64
		want  string
	}{
		{0, "0 B"}, {512, "512 B"}, {1_023, "1023 B"},
		{1_024, "1 KB"}, {1_536, "1.5 KB"}, {1_048_575, "1023.9 KB"},
		{binaryMega, "1 MB"},
		{binaryGiga + (binaryGiga*5)/100 + 1, "1.05 GB"},
		{9*binaryGiga + (binaryGiga*45)/100 + 1, "9.45 GB"},
		{9*binaryGiga + binaryGiga/2, "9.5 GB"},
		{10*binaryGiga - 1, "9.99 GB"},
		{10 * binaryGiga, "10 GB"},
		{binaryTera, "1 TB"},
		{math.MaxUint64, "16777215.99 TB"},
	}
	for _, test := range tests {
		if got := FormatBytesCompactFloor(test.value); got != test.want {
			t.Errorf("FormatBytesCompactFloor(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestFormatByteProgressBoundaries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		current, total uint64
		want           string
	}{
		{"unfinished near 2 GB stays below total", 2*binaryGiga - 5*binaryMega, 2 * binaryGiga, "1.99 GB/2.00 GB"},
		{"unfinished 1 byte short of 1 MB", binaryMega - 1, binaryMega, "1023.9 KB/1.0 MB"},
		{"completed near promotion threshold matches denominator", 1_048_550, 1_048_550, "1.0 MB/1.0 MB"},
	}
	for _, test := range tests {
		if got := formatByteProgress(test.current, test.total); got != test.want {
			t.Errorf("%s: formatByteProgress(%d, %d) = %q, want %q", test.name, test.current, test.total, got, test.want)
		}
	}
}

func TestFormatRateRollsOverLikeBytes(t *testing.T) {
	t.Parallel()
	if got := FormatRate(1_048_575); got != "1.0 MB/s" {
		t.Errorf("FormatRate(1048575) = %q, want %q", got, "1.0 MB/s")
	}
}
