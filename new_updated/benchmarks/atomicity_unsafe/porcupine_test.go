package scenario

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/anishathalye/porcupine"
)

func tryClaimSequentialSpec() porcupine.Model {
	return porcupine.Model{
		Init: func() interface{} { return false },
		Step: func(state, _, output interface{}) (bool, interface{}) {
			claimed, ok := state.(bool)
			if !ok {
				return false, state
			}
			claimedNow, ok := output.(bool)
			if !ok || claimedNow != !claimed {
				return false, state
			}
			return true, claimed || claimedNow
		},
	}
}

func TestPorcupineRejectsDoubleClaimHistory(t *testing.T) {
	const workers = 2
	job := &Job{}
	afterCheck := make(chan struct{}, workers)
	resume := make(chan struct{})
	var clock atomic.Int64
	var group sync.WaitGroup
	group.Add(workers)
	history := make([]porcupine.Operation, workers)

	for worker := 0; worker < workers; worker++ {
		worker := worker
		go func() {
			defer group.Done()
			callTime := clock.Add(1)
			claimed := job.TryClaim(afterCheck, resume)
			returnTime := clock.Add(1)
			history[worker] = porcupine.Operation{
				ClientId: worker,
				Call:     callTime,
				Output:   claimed,
				Return:   returnTime,
			}
		}()
	}

	<-afterCheck
	<-afterCheck
	close(resume)
	group.Wait()

	for _, operation := range history {
		if operation.Output != true {
			t.Fatalf("expected the controlled race to produce two successful claims, got %v", history)
		}
	}
	if porcupine.CheckOperations(tryClaimSequentialSpec(), history) {
		t.Fatal("Porcupine accepted a history where two callers successfully claimed one job")
	}
}

func TestPorcupineAcceptsSequentialClaimHistory(t *testing.T) {
	history := []porcupine.Operation{
		{Call: 1, Output: true, Return: 2},
		{Call: 3, Output: false, Return: 4},
	}
	if !porcupine.CheckOperations(tryClaimSequentialSpec(), history) {
		t.Fatal("Porcupine rejected the expected sequential claim history")
	}
}
