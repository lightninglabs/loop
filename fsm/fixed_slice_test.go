package fsm

import "testing"

func TestFixedSizeSliceZeroCapacityAndEviction(t *testing.T) {
	zero := NewFixedSizeSlice[int](0)
	zero.Add(42)
	if got := zero.Get(); len(got) != 0 {
		t.Fatalf("expected empty slice for maxLen=0, got %v", got)
	}

	fs := NewFixedSizeSlice[int](2)
	fs.Add(1)
	fs.Add(2)
	fs.Add(3)
	got := fs.Get()
	if len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Fatalf("expected [2 3], got %v", got)
	}
}
