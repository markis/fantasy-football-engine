package util

import (
	"context"
	"fmt"
)

// BatchErrors collects the outcomes of the items of a batch job, which goes on
// when an item fails, to tell whether the job as a whole failed. It is not safe
// for concurrent use.
type BatchErrors struct {
	tried, failed int
	first         error
}

// Record adds the outcome of one item; nil is a success. An item that was left
// out on purpose is not an outcome.
func (b *BatchErrors) Record(err error) {
	b.tried++
	if err == nil {
		return
	}
	b.failed++
	if b.first == nil {
		b.first = err
	}
}

// Err returns an error if ctx has ended or if every item failed, as in an
// outage. A job that got some of its work done did not fail; its callers log the
// single failures.
func (b *BatchErrors) Err(ctx context.Context, job string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: stopped after %d: %w", job, b.tried, err)
	}
	if b.failed == 0 || b.failed < b.tried {
		return nil
	}
	return fmt.Errorf("%s: all %d failed, the first with: %w", job, b.failed, b.first)
}

// Failed returns how many items failed.
func (b *BatchErrors) Failed() int {
	return b.failed
}
