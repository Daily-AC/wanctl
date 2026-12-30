package capture

import "testing"

func TestVideoEncoderCategoryWords(t *testing.T) {
	// f79eac7d-e545-4387-bdee-d647d7bde42a, as consumed by MFTEnumEx.
	want := [2]uint64{0x4387e545f79eac7d, 0x2ae4bdd747d6eebd}
	if got := videoEncoderCategory(); got != want {
		t.Fatalf("GUID register words = %#x, want %#x", got, want)
	}
}
