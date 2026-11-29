package main

import (
	"fmt"
	"sync"
)

type Application struct {
	// Shared application state
	counter    int
	jobClaimed bool
	claimCount int

	// Synchronization for the order state
	claimMu sync.Mutex

	// Shared resources
	lockA sync.Mutex
	lockB sync.Mutex

	// Channels used by the two workers to coordinate
	aRaceDone chan struct{}
	bRaceDone chan struct{}

	aChecked chan struct{}
	bChecked chan struct{}

	aClaimDone chan struct{}
	bClaimDone chan struct{}

	aLockHeld chan struct{}
	bLockHeld chan struct{}
}

// Both workers execute this same application workflow.
func runWorker(app *Application, worker string) {
	fmt.Println(worker, ": starting order processing")

	// PHASE 1: DATA RACE
	// Both workers update the same counter without a lock.
	for i := 0; i < 100000; i++ {
		app.counter++
	}

	fmt.Println(worker, ": finished counter updates")

	if worker == "A" {
		close(app.aRaceDone)
		<-app.bRaceDone
	} else {
		close(app.bRaceDone)
		<-app.aRaceDone
	}

	// PHASE 2: ATOMICITY VIOLATION
	// Both workers check whether the same order is available.
	app.claimMu.Lock()
	available := !app.jobClaimed
	app.claimMu.Unlock()

	if worker == "A" {
		close(app.aChecked)
		<-app.bChecked
	} else {
		close(app.bChecked)
		<-app.aChecked
	}

	// The check and claim are separate operations.
	// Both workers can therefore claim the same order.
	if available {
		app.claimMu.Lock()
		app.jobClaimed = true
		app.claimCount++
		app.claimMu.Unlock()

		fmt.Println(worker, ": claimed the order")
	}

	if worker == "A" {
		close(app.aClaimDone)
		<-app.bClaimDone
	} else {
		close(app.bClaimDone)
		<-app.aClaimDone
	}

	// PHASE 3: DEADLOCK
	// The two workers acquire the same locks in opposite orders.
	if worker == "A" {
		app.lockA.Lock()
		close(app.aLockHeld)
		<-app.bLockHeld

		fmt.Println("A: trying to acquire lockB")
		app.lockB.Lock()
	} else {
		app.lockB.Lock()
		close(app.bLockHeld)
		<-app.aLockHeld

		fmt.Println("B: trying to acquire lockA")
		app.lockA.Lock()
	}
}

func main() {
	app := &Application{
		aRaceDone:  make(chan struct{}),
		bRaceDone:  make(chan struct{}),
		aChecked:   make(chan struct{}),
		bChecked:   make(chan struct{}),
		aClaimDone: make(chan struct{}),
		bClaimDone: make(chan struct{}),
		aLockHeld:  make(chan struct{}),
		bLockHeld:  make(chan struct{}),
	}

	// Worker B is launched as the second goroutine.
	go runWorker(app, "B")

	// main itself acts as Worker A.
	runWorker(app, "A")
}
