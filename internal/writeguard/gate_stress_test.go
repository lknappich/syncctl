package writeguard

import (
	"context"
	"sync"
	"testing"
	"time"
)

// A promotion that gave up waiting reopens the gate while its waiter is still
// there; writes starting then must not crash the process.
func TestGateSurvivesReopeningAfterATimedOutClose(t *testing.T) {
	gate := NewGate()
	expired, cancel := context.WithCancel(context.Background())
	cancel()

	stop := time.After(2 * time.Second)
	var writers sync.WaitGroup
	done := make(chan struct{})
	for range 8 {
		writers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if _, leave, err := gate.enter(context.Background()); err == nil {
					leave()
				}
			}
		})
	}
	for running := true; running; {
		select {
		case <-stop:
			running = false
		default:
			_ = gate.Close(expired)
			gate.Open()
		}
	}
	close(done)
	writers.Wait()

	ctx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	if err := gate.Close(ctx); err != nil {
		t.Fatalf("idle gate: %v", err)
	}
}
