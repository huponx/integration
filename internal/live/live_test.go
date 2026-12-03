package live

import "testing"

func TestTopicIsPerOwner(t *testing.T) {
	if Topic("w", "a") == Topic("w", "b") || Topic("w", "a") == Topic("x", "a") {
		t.Fatal("the topic must name the workspace and the owner")
	}
	Publish(nil, nil, "w", "a", EntityConnections) // no bus: nothing, no panic
}
