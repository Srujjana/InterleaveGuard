package scenario

import (
	"sync"
	"testing"
)

func TestInterleaveGuard_IncrementRace(t *testing.T) {
	c := &Counter{}
	var wg sync.WaitGroup

	read1 := make(chan struct{})
	read2 := make(chan struct{})
	release := make(chan struct{})

	wg.Add(2)

	var val1, val2 int

	go func() {
		defer wg.Done()
		val1 = c.Value
		close(read1)
		<-release
		c.Value = val1 + 1
	}()

	go func() {
		defer wg.Done()
		val2 = c.Value
		close(read2)
		<-release
		c.Value = val2 + 1
	}()

	<-read1
	<-read2
	close(release)

	wg.Wait()
	if c.Value != 1 {
		t.Fatalf("expected lost update: got %d, want 1", c.Value)
	}
}
