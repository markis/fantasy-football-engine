package db

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

type writeGroupKey struct{}

func TestWriteGroup_KeepsValuesAndEndsWhenDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A deadline of the job must not end the group early either.
		ctx, cancelJob := context.WithTimeout(context.WithValue(t.Context(), writeGroupKey{}, "trace"), writeGroupGrace)
		defer cancelJob()
		groupCtx, done, err := WriteGroup(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := groupCtx.Value(writeGroupKey{}); got != "trace" {
			t.Errorf("value of the job context = %v, want it kept", got)
		}
		<-ctx.Done()
		if err := groupCtx.Err(); err != nil {
			t.Errorf("group ended with its job: %v", err)
		}
		done()
		if err := groupCtx.Err(); !errors.Is(err, context.Canceled) {
			t.Errorf("group context after done = %v, want it released", err)
		}
	})
}
