package worker

import (
	"context"
	"testing"
)

// Without a workspace directory the sweep is a no-op (the service started without the role to ask).
func TestSweepOrphansWithoutDirectoryDoesNothing(t *testing.T) {
	w := New(Deps{})
	if err := w.SweepOrphans(context.Background()); err != nil {
		t.Fatal(err)
	}
}
