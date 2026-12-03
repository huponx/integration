// Package live is the realtime message of integration: what a change of a connection tells the devices of its owner. The
// service (after a write RPC) and the worker (after a sync) publish it on the same topic. A connection belongs to its
// owner, so the topic is the one of the owner in the workspace: nobody else hears that something happened.
package live

import (
	"context"

	"github.com/huponx/gocommon/logging"
	"github.com/huponx/gocommon/realtime"
	"go.uber.org/zap"
)

// What a change touched: the hint of an event (no data travels; the devices read again).
const (
	EntityConnections = "connections"
	EntityRecords     = "records"
)

// Event is the message of the topic.
type Event struct {
	Entity string `json:"entity"`
}

// Topic is the pub/sub topic of the connections of a user in a workspace.
func Topic(workspaceID, userID string) string {
	return "integration:ws:" + workspaceID + ":user:" + userID
}

// Publish tells the devices of the owner that something changed. It runs after the commit; a failure is only logged
// because a lost message is covered by the refetch the devices make on reconnect and on focus. A nil bus publishes nothing.
func Publish(ctx context.Context, bus *realtime.Bus, workspaceID, userID, entity string) {
	if bus == nil || workspaceID == "" || userID == "" {
		return
	}
	if err := bus.Publish(context.WithoutCancel(ctx), Topic(workspaceID, userID), Event{Entity: entity}); err != nil {
		logging.FromCtx(ctx).Warn("publish realtime event", zap.String("workspace", workspaceID), zap.String("entity", entity), zap.Error(err))
	}
}
