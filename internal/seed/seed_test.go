package seed

import "testing"

func TestEVNSpecValidates(t *testing.T) {
	if err := Validate(); err != nil {
		t.Fatal(err)
	}
}
