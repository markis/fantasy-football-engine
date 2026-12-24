package db

import (
	"context"
	"fmt"
	"time"
)

// writeGroupGrace is how long a write group may go on after its job has been
// canceled. It has to fit into the time a supervisor leaves between SIGTERM
// and SIGKILL, which is 10 seconds by default with Docker.
const writeGroupGrace = 5 * time.Second

// WriteGroup returns a context for a group of separate statements that are only
// right together, such as storing the facts of one news item. Canceling ctx, as
// a shutdown does, doesn't cut the group in half: once begun, it still has
// writeGroupGrace to finish. The caller must call the returned function when
// the group is done.
//
// A group doesn't begin if ctx has already ended, and the error says so. The
// reads before it may have been cut short then, and a lookup that failed can
// look like one that found nothing.
//
// Use it for the writes only. Work that turns a canceled request into a stored
// result has to stop with ctx.
func WriteGroup(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("write group not started: %w", err)
	}
	groupCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(writeGroupGrace, cancel) })
	return groupCtx, func() {
		stop()
		cancel()
	}, nil
}
