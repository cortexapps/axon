package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// The SDK's Run can ignore cancellation; shutdown must not wait for it.
func TestRunUntilDoneReturnsOnCancelEvenIfRunIgnoresIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	blocked := make(chan struct{})
	defer close(blocked)

	result := make(chan error, 1)
	go func() {
		result <- runUntilDone(ctx, func(context.Context) error { <-blocked; return nil })
	}()
	cancel()

	select {
	case err := <-result:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("runUntilDone did not return after cancellation")
	}
}

func TestRunUntilDonePropagatesRunErrors(t *testing.T) {
	err := runUntilDone(context.Background(), func(context.Context) error { return errors.New("stream broke") })
	assert.EqualError(t, err, "stream broke")
}

func TestRunUntilDoneTreatsCancellationAsCleanExit(t *testing.T) {
	err := runUntilDone(context.Background(), func(context.Context) error { return context.Canceled })
	assert.NoError(t, err)
}
