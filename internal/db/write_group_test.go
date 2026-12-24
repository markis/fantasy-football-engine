package db

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestWriteGroup_OutlivesCancelByGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancelJob := context.WithCancel(t.Context())
		defer cancelJob()

		groupCtx, done, err := WriteGroup(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done()

		// The limit counts from the cancellation, not from the start of the
		// group: a slow database alone must not cut it short.
		time.Sleep(10 * writeGroupGrace)
		cancelJob()
		time.Sleep(writeGroupGrace - time.Millisecond)
		synctest.Wait()
		if groupCtx.Err() != nil {
			t.Fatal("group canceled before its grace period was over")
		}

		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if !errors.Is(groupCtx.Err(), context.Canceled) {
			t.Fatalf("group still running after its grace period: %v", groupCtx.Err())
		}
	})
}

func TestWriteGroup_DoesNotStartWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := WriteGroup(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
}
